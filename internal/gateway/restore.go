package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/protocol"
	"github.com/ACnoway/duobei/internal/store"
)

var (
	ErrRestoreDevice   = errors.New("目标设备不可用，请检查设备是否在线、已授权并开启恢复接收")
	ErrRestoreDenied   = errors.New("恢复目录未授权、权限不足或路径不安全")
	ErrRestoreActive   = errors.New("目标设备正在接收其他恢复任务，请稍后再试")
	ErrRestoreTransfer = errors.New("目标设备未确认恢复，请核查目标目录后再试")
)

// A remote destination stays pinned to the very connection that checked the
// directory. A reconnect, even with the same key and generation, cannot take over.
type RestoreSession struct {
	g     *Gateway
	lc    *liveConn
	owner string
}

// RestoreDestination returns (nil, nil) only for an explicitly verified local node.
func (g *Gateway) RestoreDestination(ctx context.Context, owner, node string) (*RestoreSession, error) {
	var local bool
	if node == "" || g.db.SQL.QueryRowContext(ctx, `SELECT is_local FROM nodes WHERE id=? AND owner_id=? AND revoked_at IS NULL`, node, owner).Scan(&local) != nil {
		return nil, ErrRestoreDevice
	}
	if local {
		return nil, nil
	}
	g.mu.RLock()
	lc := g.conns[node]
	g.mu.RUnlock()
	if lc == nil {
		return nil, ErrRestoreDevice
	}
	return &RestoreSession{g: g, lc: lc, owner: owner}, nil
}

func (s *RestoreSession) Closed() <-chan struct{} { return s.lc.closed }

// Serialize authorization and the bounded write with session replacement and
// revocation. Never hold the session lock (or SQLite) while waiting for an ACK.
func (s *RestoreSession) send(ctx context.Context, env protocol.Envelope) error {
	g, lc := s.g, s.lc
	lock := g.sessionLock(lc.nodeID)
	lock.Lock()
	defer lock.Unlock()
	g.mu.RLock()
	current := g.conns[lc.nodeID] == lc
	g.mu.RUnlock()
	if !current {
		return ErrRestoreDevice
	}
	var raw, roles string
	err := g.db.SQL.QueryRowContext(ctx, `SELECT n.capabilities_json,e.allowed_roles_json FROM nodes n
 JOIN enrollments e ON e.node_id=n.id AND e.owner_id=n.owner_id AND e.used_at IS NOT NULL
 JOIN device_sessions s ON s.node_id=n.id AND s.generation=n.generation
 WHERE n.id=? AND n.generation=? AND n.owner_id=? AND n.is_local=0 AND n.revoked_at IS NULL
 AND n.max_concurrency>0 AND s.connection_id=? AND s.disconnected_at IS NULL`, lc.nodeID, lc.generation, s.owner, lc.connID).Scan(&raw, &roles)
	var caps struct {
		Receive bool     `json:"restoreReceive"`
		Roots   []string `json:"allowedRestores"`
	}
	var allowed []string
	if err != nil || json.Unmarshal([]byte(raw), &caps) != nil || !caps.Receive || len(caps.Roots) == 0 ||
		json.Unmarshal([]byte(roles), &allowed) != nil || (!slices.Contains(allowed, "storage") && !slices.Contains(allowed, "runner")) {
		return ErrRestoreDevice
	}
	select {
	case <-ctx.Done():
		return ErrRestoreTransfer
	case <-lc.closed:
		return ErrRestoreDevice
	default:
	}
	if err := lc.send(env); err != nil {
		_ = lc.ws.Close()
		return ErrRestoreTransfer
	}
	return nil
}

func (s *RestoreSession) Command(ctx context.Context, cmd protocol.RestoreCommand) (protocol.RestoreReply, error) {
	timeout := 30 * time.Second
	if cmd.Action == "finish" {
		timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	id := store.NewID("msg")
	lc := s.lc
	ch := make(chan protocol.RestoreReply, 1)
	lc.restores.Store(id, ch)
	defer lc.restores.Delete(id)
	var empty protocol.RestoreReply
	if err := s.send(ctx, protocol.Envelope{V: protocol.ProtocolVersion, Type: protocol.TypeRestoreCommand, MessageID: id, NodeID: lc.nodeID, Generation: lc.generation, Payload: mustRaw(cmd)}); err != nil {
		return empty, err
	}
	select {
	case <-ctx.Done():
	case <-lc.closed:
	case reply := <-ch:
		switch reply.Code {
		case "ok":
			if cmd.Action == "browse" && reply.Items == nil {
				return empty, ErrRestoreTransfer
			}
			return reply, nil
		case "denied":
			return empty, ErrRestoreDenied
		case "not_empty":
			return empty, store.ErrConflict
		case "busy":
			return empty, ErrRestoreActive
		}
	}
	return empty, ErrRestoreTransfer
}

func (lc *liveConn) restoreReply(env protocol.Envelope) {
	if env.V != protocol.ProtocolVersion || env.NodeID != lc.nodeID || env.Generation != lc.generation || env.AttemptID != "" || env.Epoch != 0 || env.Seq != 0 {
		return
	}
	v, ok := lc.restores.LoadAndDelete(env.MessageID)
	if !ok {
		return
	}
	var reply protocol.RestoreReply
	if len(env.Payload) > 256<<10 || json.Unmarshal(env.Payload, &reply) != nil || len(reply.Items) > 200 || (reply.Empty && len(reply.Items) > 0) {
		reply = protocol.RestoreReply{Code: "failed"}
	}
	for _, name := range reply.Items {
		if name == "" || len(name) > 1024 || strings.HasPrefix(name, ".") || strings.ContainsAny(name, "/\\:\x00\r\n") {
			reply = protocol.RestoreReply{Code: "failed"}
			break
		}
	}
	v.(chan protocol.RestoreReply) <- reply
}
