package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"

	"github.com/ACnoway/duobei/internal/protocol"
	"github.com/ACnoway/duobei/internal/store"
)

// An offer cannot execute. A start may have arrived even if its connection
// never reported a single event. No clock or fresh login proves it stopped.
func endSessions(ctx context.Context, tx *sql.Tx, node string) error {
	now := store.NowMillis()
	if _, err := tx.ExecContext(ctx, `UPDATE device_sessions SET disconnected_at=? WHERE disconnected_at IS NULL AND (?='' OR node_id=?)`, now, node, node); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE remote_captures SET state=CASE state WHEN 'offered' THEN 'failed' ELSE 'unknown' END,
 finished_at=CASE WHEN state='offered' THEN ? END WHERE state IN ('offered','running') AND (?='' OR node_id=?)`, now, node, node); err != nil {
		return err
	}
	if node != "" {
		_, err := tx.ExecContext(ctx, `UPDATE attempts SET state='unknown' WHERE node_id=? AND state IN ('offered','running')`, node)
		return err
	}
	return nil
}

// RecoverSessions runs once at panel startup, before listening for connections.
func (g *Gateway) RecoverSessions(ctx context.Context) error {
	return g.db.WithTx(ctx, func(tx *sql.Tx) error { return endSessions(ctx, tx, "") })
}

// Session changes serialize independently of the online map: readers may
// consult IsOnline while iterating SQL rows on the sole SQLite connection.
func (g *Gateway) sessionLock(node string) *sync.Mutex {
	m, _ := g.sessions.LoadOrStore(node, new(sync.Mutex))
	return m.(*sync.Mutex)
}

func (g *Gateway) activate(ctx context.Context, lc *liveConn, addr string, raw json.RawMessage) error {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	var caps struct {
		Capture *protocol.CaptureProfile `json:"capture"`
	}
	if json.Unmarshal(raw, &caps) == nil {
		lc.capture = caps.Capture
	}
	lock := g.sessionLock(lc.nodeID)
	lock.Lock()
	defer lock.Unlock()
	err := g.db.WithTx(ctx, func(tx *sql.Tx) error {
		now := store.NowMillis()
		if err := requireOne(tx.ExecContext(ctx, `UPDATE nodes SET capabilities_json=?,seen_at=?,address=? WHERE id=? AND generation=? AND revoked_at IS NULL AND is_local=0`, string(raw), now, addr, lc.nodeID, lc.generation)); err != nil {
			return err
		}
		if err := endSessions(ctx, tx, lc.nodeID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO device_sessions(connection_id,node_id,generation,remote_addr,connected_at,last_heartbeat_at) VALUES(?,?,?,?,?,?)`, lc.connID, lc.nodeID, lc.generation, addr, now, now)
		return err
	})
	if err != nil {
		return err
	}
	g.mu.Lock()
	old := g.conns[lc.nodeID]
	g.conns[lc.nodeID] = lc
	g.mu.Unlock()
	if old != nil {
		_ = old.ws.Close()
	}
	return nil
}

func (g *Gateway) disconnect(lc *liveConn) {
	close(lc.closed)
	lock := g.sessionLock(lc.nodeID)
	lock.Lock()
	g.mu.Lock()
	current := g.conns[lc.nodeID] == lc
	if current {
		delete(g.conns, lc.nodeID)
	}
	g.mu.Unlock()
	if current {
		ctx := context.Background()
		_ = g.db.WithTx(ctx, func(tx *sql.Tx) error { return endSessions(ctx, tx, lc.nodeID) })
	}
	lock.Unlock()
	if current {
		g.broadcast("node.offline", map[string]any{"nodeId": lc.nodeID, "connectionId": lc.connID})
	}
}
