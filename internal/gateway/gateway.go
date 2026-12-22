package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/protocol"
	"github.com/ACnoway/duobei/internal/store"
)

var (
	ErrNodeOffline    = errors.New("target node is offline")
	ErrNodeRevoked    = errors.New("device is revoked")
	ErrReplayDetected = errors.New("replay authentication rejected")
	ErrInvalidProof   = errors.New("invalid device signature proof")
	ErrEnrollInvalid  = errors.New("invalid or expired enrollment token")
)

const (
	maxHandshakeBytes = 128 << 10 // enrollment request or a single hello/proof
	maxControlBytes   = 4 << 20   // allow larger authenticated reconciliation reports
	challengeTTL      = 30 * time.Second
)

type ResultCallback func(ctx context.Context, nodeID, attemptID string, seq int, res protocol.TaskResultPayload) error

type EventBroadcaster func(kind string, payload any)

type EnrollmentResult struct {
	ID           string   `json:"id"`
	Token        string   `json:"token"`
	NameHint     string   `json:"nameHint"`
	AllowedRoles []string `json:"allowedRoles"`
	ExpiresAt    int64    `json:"expiresAt"`
}

type liveConn struct {
	nodeID     string
	generation int
	connID     string
	ws         *websocket.Conn
	writeMu    sync.Mutex
	closed     chan struct{}
}

func (lc *liveConn) send(env protocol.Envelope) error {
	lc.writeMu.Lock()
	defer lc.writeMu.Unlock()
	_ = lc.ws.SetWriteDeadline(time.Now().Add(15 * time.Second))
	return lc.ws.WriteJSON(env)
}

type pendingOffer struct {
	nodeID string
	epoch  int
	ch     chan protocol.Envelope
}

type Gateway struct {
	db       *store.DB
	serverID string
	upgrader websocket.Upgrader

	mu            sync.RWMutex
	conns         map[string]*liveConn // nodeID -> active conn
	nonces        nonceWindow
	pendingOffers map[string]*pendingOffer // attemptID -> accept/reject waiter
	onResult      ResultCallback
	onEvent       EventBroadcaster
}

func New(db *store.DB, serverID string) *Gateway {
	if serverID == "" {
		serverID = "duobei-server"
	}
	return &Gateway{
		db:       db,
		serverID: serverID,
		upgrader: websocket.Upgrader{
			HandshakeTimeout: 10 * time.Second,
			CheckOrigin:      func(r *http.Request) bool { return true },
		},
		conns:         make(map[string]*liveConn),
		pendingOffers: make(map[string]*pendingOffer),
	}
}

func (g *Gateway) SetResultCallback(cb ResultCallback) {
	g.mu.Lock()
	g.onResult = cb
	g.mu.Unlock()
}

func (g *Gateway) SetEventBroadcaster(cb EventBroadcaster) {
	g.mu.Lock()
	g.onEvent = cb
	g.mu.Unlock()
}

func (g *Gateway) broadcast(kind string, payload any) {
	g.mu.RLock()
	cb := g.onEvent
	g.mu.RUnlock()
	if cb != nil {
		cb(kind, payload)
	}
}

// CreateEnrollment generates a one-time enrollment token (default 10 minutes TTL). Only SHA-256 hash is persisted.
func (g *Gateway) CreateEnrollment(ctx context.Context, ownerID, nameHint string, allowedRoles []string, ttl time.Duration, reqID string) (*EnrollmentResult, error) {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	if len(allowedRoles) == 0 {
		allowedRoles = []string{"source", "storage", "runner"}
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	rawToken := "enr_" + hex.EncodeToString(buf)
	tokenHash := auth.HashToken(rawToken)
	id := store.NewID("enr")
	now := store.NowMillis()
	expiresAt := now + ttl.Milliseconds()
	rolesJSON, _ := json.Marshal(allowedRoles)

	_, err := g.db.SQL.ExecContext(ctx, `
		INSERT INTO enrollments(id, owner_id, token_hash, name_hint, allowed_roles_json, expires_at, created_at)
		VALUES(?,?,?,?,?,?,?)
	`, id, ownerID, tokenHash, nameHint, string(rolesJSON), expiresAt, now)
	if err != nil {
		return nil, err
	}
	_ = g.db.RecordAudit(ctx, ownerID, "node.enrollment_create", id, "allow", reqID)
	return &EnrollmentResult{
		ID:           id,
		Token:        rawToken,
		NameHint:     nameHint,
		AllowedRoles: allowedRoles,
		ExpiresAt:    expiresAt,
	}, nil
}

// HandleEnroll implements POST /agent/v1/enroll (single-use token + idempotent retry with same public key).
func (g *Gateway) HandleEnroll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token        string          `json:"token"`
		Name         string          `json:"name"`
		PublicKeyB64 string          `json:"publicKey"`
		ProofB64     string          `json:"proof"`
		Capabilities json.RawMessage `json:"capabilities"`
	}
	// Read through EOF: decoding just the first JSON value would miss oversized
	// trailing data, including on chunked requests without a Content-Length.
	r.Body = http.MaxBytesReader(w, r.Body, maxHandshakeBytes)
	body, err := io.ReadAll(r.Body)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeGWError(w, http.StatusRequestEntityTooLarge, "ENROLL_TOO_LARGE", "设备注册请求过大")
		return
	}
	if err != nil || json.Unmarshal(body, &req) != nil {
		writeGWError(w, http.StatusBadRequest, "INVALID_JSON", "设备注册请求格式错误")
		return
	}
	pub, err := base64.StdEncoding.DecodeString(req.PublicKeyB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		writeGWError(w, http.StatusUnprocessableEntity, "INVALID_PUBLIC_KEY", "无效的 Ed25519 设备公钥")
		return
	}
	if !protocol.VerifyEnrollProof(pub, req.Token, req.ProofB64) {
		writeGWError(w, http.StatusForbidden, "INVALID_PROOF", "设备私钥签名校验失败")
		return
	}
	if len(req.Capabilities) == 0 {
		req.Capabilities = json.RawMessage(`{}`)
	}

	tokenHash := auth.HashToken(req.Token)
	now := store.NowMillis()
	var (
		nodeID     string
		generation int
	)

	err = g.db.WithTx(r.Context(), func(tx *sql.Tx) error {
		var (
			enrID     string
			ownerID   string
			nameHint  string
			expiresAt int64
			usedAt    sql.NullInt64
			boundNode sql.NullString
		)
		err := tx.QueryRowContext(r.Context(), `
			SELECT id, owner_id, name_hint, expires_at, used_at, node_id
			FROM enrollments WHERE token_hash=?
		`, tokenHash).Scan(&enrID, &ownerID, &nameHint, &expiresAt, &usedAt, &boundNode)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEnrollInvalid
		}
		if err != nil {
			return err
		}

		// Idempotent recovery: if response was lost, allow the SAME public key to retrieve its binding.
		if usedAt.Valid {
			if boundNode.Valid {
				var existingPub []byte
				var gen int
				if err := tx.QueryRowContext(r.Context(), `SELECT public_key, generation FROM nodes WHERE id=? AND owner_id=? AND revoked_at IS NULL`, boundNode.String, ownerID).Scan(&existingPub, &gen); err == nil {
					if string(existingPub) == string(pub) {
						nodeID = boundNode.String
						generation = gen
						return nil
					}
				}
			}
			return ErrEnrollInvalid
		}
		if now >= expiresAt {
			return ErrEnrollInvalid
		}

		// Prefer the name chosen by the owner over the agent's automatic hostname.
		name := nameHint
		if name == "" {
			name = req.Name
		}
		if name == "" {
			name = "remote-agent"
		}
		nodeID = store.NewID("nod")
		generation = 1
		if _, err := tx.ExecContext(r.Context(), `
			INSERT INTO nodes(id, owner_id, name, public_key, generation, capabilities_json, address, seen_at, is_local)
			VALUES(?,?,?,?,1,?,?,?,0)
		`, nodeID, ownerID, name, pub, string(req.Capabilities), r.RemoteAddr, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(r.Context(), `
			UPDATE enrollments SET used_at=?, node_id=? WHERE id=?
		`, now, nodeID, enrID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrEnrollInvalid) {
			writeGWError(w, http.StatusForbidden, "ENROLL_INVALID", "注册码无效、已使用或已过期")
			return
		}
		writeGWError(w, http.StatusConflict, "ENROLL_FAILED", err.Error())
		return
	}

	_ = g.db.RecordAudit(r.Context(), nodeID, "agent.enroll", nodeID, "allow", store.NewID("req"))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"nodeId":     nodeID,
		"generation": generation,
		"serverId":   g.serverID,
	})
}

// HandleConnect upgrades to WebSocket and executes Ed25519 challenge-response authentication + control loop.
func (g *Gateway) HandleConnect(w http.ResponseWriter, r *http.Request) {
	ws, err := g.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	ws.SetReadLimit(maxHandshakeBytes)
	_ = ws.SetWriteDeadline(time.Now().Add(30 * time.Second))

	// 1. Read hello
	_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
	var helloEnv protocol.Envelope
	if err := ws.ReadJSON(&helloEnv); err != nil || helloEnv.Type != protocol.TypeHello {
		return
	}
	var hello protocol.HelloPayload
	if err := json.Unmarshal(helloEnv.Payload, &hello); err != nil || hello.NodeID == "" {
		return
	}

	var (
		pubKey     []byte
		generation int
		revokedAt  sql.NullInt64
	)
	err = g.db.SQL.QueryRowContext(r.Context(), `
		SELECT public_key, generation, revoked_at FROM nodes WHERE id=?
	`, hello.NodeID).Scan(&pubKey, &generation, &revokedAt)
	if err != nil || revokedAt.Valid {
		_ = ws.WriteJSON(protocol.Envelope{
			V: protocol.ProtocolVersion, Type: protocol.TypeError,
			Payload: mustRaw(map[string]string{"code": "NODE_REVOKED_OR_UNKNOWN", "message": "device unknown or revoked"}),
		})
		return
	}

	// 2. Issue challenge
	nonceBytes := make([]byte, 24)
	if _, err := rand.Read(nonceBytes); err != nil {
		return
	}
	nonce := hex.EncodeToString(nonceBytes)
	connID := store.NewID("con")
	expiresAt := store.NowMillis() + challengeTTL.Milliseconds()

	challenge := protocol.ChallengePayload{
		ServerID:     g.serverID,
		NodeID:       hello.NodeID,
		ConnectionID: connID,
		Nonce:        nonce,
		ExpiresAt:    expiresAt,
	}
	if err := ws.WriteJSON(protocol.Envelope{
		V: protocol.ProtocolVersion, Type: protocol.TypeChallenge, MessageID: store.NewID("msg"),
		NodeID: hello.NodeID, Payload: mustRaw(challenge),
	}); err != nil {
		return
	}

	// 3. Read proof and verify Ed25519 signature + anti-replay nonce
	_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
	var proofEnv protocol.Envelope
	if err := ws.ReadJSON(&proofEnv); err != nil || proofEnv.Type != protocol.TypeProof {
		return
	}
	var proof protocol.ProofPayload
	if err := json.Unmarshal(proofEnv.Payload, &proof); err != nil {
		return
	}
	if proof.Nonce != nonce || proof.ConnectionID != connID || store.NowMillis() > expiresAt {
		_ = ws.WriteJSON(protocol.Envelope{V: 1, Type: protocol.TypeError, Payload: mustRaw(map[string]string{"code": "CHALLENGE_EXPIRED"})})
		return
	}
	if !protocol.VerifyChallenge(ed25519.PublicKey(pubKey), g.serverID, hello.NodeID, connID, nonce, expiresAt, proof.SignatureB64) {
		_ = g.db.RecordAudit(r.Context(), hello.NodeID, "agent.connect", hello.NodeID, "deny:bad_signature", connID)
		_ = ws.WriteJSON(protocol.Envelope{V: 1, Type: protocol.TypeError, Payload: mustRaw(map[string]string{"code": "INVALID_SIGNATURE"})})
		return
	}
	if !g.nonces.consume(nonce, expiresAt) {
		_ = ws.WriteJSON(protocol.Envelope{V: 1, Type: protocol.TypeError, Payload: mustRaw(map[string]string{"code": "REPLAY_DETECTED"})})
		return
	}
	ws.SetReadLimit(maxControlBytes)

	// 4. Register active session
	now := store.NowMillis()
	if len(hello.Capabilities) > 0 {
		_, _ = g.db.SQL.ExecContext(r.Context(), `UPDATE nodes SET capabilities_json=?, seen_at=?, address=? WHERE id=?`,
			string(hello.Capabilities), now, r.RemoteAddr, hello.NodeID)
	} else {
		_, _ = g.db.SQL.ExecContext(r.Context(), `UPDATE nodes SET seen_at=?, address=? WHERE id=?`, now, r.RemoteAddr, hello.NodeID)
	}
	_, _ = g.db.SQL.ExecContext(r.Context(), `
		INSERT INTO device_sessions(connection_id, node_id, generation, remote_addr, connected_at, last_heartbeat_at)
		VALUES(?,?,?,?,?,?)
	`, connID, hello.NodeID, generation, r.RemoteAddr, now, now)

	lc := &liveConn{
		nodeID:     hello.NodeID,
		generation: generation,
		connID:     connID,
		ws:         ws,
		closed:     make(chan struct{}),
	}

	g.mu.Lock()
	if old, ok := g.conns[hello.NodeID]; ok {
		_ = old.ws.Close()
	}
	g.conns[hello.NodeID] = lc
	g.mu.Unlock()

	defer func() {
		close(lc.closed)
		g.mu.Lock()
		if cur, ok := g.conns[hello.NodeID]; ok && cur == lc {
			delete(g.conns, hello.NodeID)
		}
		g.mu.Unlock()
		_, _ = g.db.SQL.ExecContext(context.Background(), `UPDATE device_sessions SET disconnected_at=? WHERE connection_id=?`, store.NowMillis(), connID)
		// Mark any running attempts on this disconnected node as unknown so conflict locks stay held until reconciliation!
		_, _ = g.db.SQL.ExecContext(context.Background(), `UPDATE attempts SET state='unknown' WHERE node_id=? AND state IN ('offered','running')`, hello.NodeID)
		g.broadcast("node.offline", map[string]any{"nodeId": hello.NodeID, "connectionId": connID})
	}()

	ready := protocol.ReadyPayload{
		NodeID:       hello.NodeID,
		Generation:   generation,
		ConnectionID: connID,
		HeartbeatSec: 15,
	}
	if err := lc.send(protocol.Envelope{
		V: protocol.ProtocolVersion, Type: protocol.TypeReady, MessageID: store.NewID("msg"),
		NodeID: hello.NodeID, Generation: generation, Payload: mustRaw(ready),
	}); err != nil {
		return
	}

	g.broadcast("node.online", map[string]any{"nodeId": hello.NodeID, "connectionId": connID})

	// 5. Message loop (60s read deadline)
	for {
		_ = ws.SetReadDeadline(time.Now().Add(60 * time.Second))
		var env protocol.Envelope
		if err := ws.ReadJSON(&env); err != nil {
			return
		}
		g.handleMessage(r.Context(), lc, env)
	}
}

func (g *Gateway) handleMessage(ctx context.Context, lc *liveConn, env protocol.Envelope) {
	// v1 allows these envelope fields to be omitted. They never establish identity.
	if (env.NodeID != "" && env.NodeID != lc.nodeID) || (env.Generation != 0 && env.Generation != lc.generation) {
		return
	}
	now := store.NowMillis()
	switch env.Type {
	case protocol.TypeHeartbeat:
		_, _ = g.db.SQL.ExecContext(ctx, `UPDATE nodes SET seen_at=? WHERE id=?`, now, lc.nodeID)
		_, _ = g.db.SQL.ExecContext(ctx, `UPDATE device_sessions SET last_heartbeat_at=? WHERE connection_id=?`, now, lc.connID)
		// A v1 heartbeat response refreshes the Agent's read deadline even
		// during long idle periods. It never acknowledges a task or a lease.
		if err := lc.send(protocol.Envelope{V: protocol.ProtocolVersion, Type: protocol.TypeHeartbeat,
			NodeID: lc.nodeID, Generation: lc.generation, MessageID: store.NewID("msg")}); err != nil {
			_ = lc.ws.Close()
		}

	case protocol.TypeTaskAccept, protocol.TypeTaskReject:
		g.mu.RLock()
		po, ok := g.pendingOffers[env.AttemptID]
		current := g.conns[lc.nodeID] == lc
		g.mu.RUnlock()
		if ok && current && po.nodeID == lc.nodeID && po.epoch == env.Epoch {
			select {
			case po.ch <- env:
			default:
			}
		}

	case protocol.TypeLeaseRenew:
		// Reject stale generation or revoked device
		var gen int
		var revoked sql.NullInt64
		if err := g.db.SQL.QueryRowContext(ctx, `SELECT generation, revoked_at FROM nodes WHERE id=?`, lc.nodeID).Scan(&gen, &revoked); err != nil || revoked.Valid || gen != lc.generation {
			_ = lc.send(protocol.Envelope{V: 1, Type: protocol.TypeError, AttemptID: env.AttemptID, Payload: mustRaw(map[string]string{"code": "LEASE_DENIED"})})
			return
		}
		newLease := now + 90_000
		res, err := g.db.SQL.ExecContext(ctx, `
			UPDATE attempts SET lease_until=? WHERE id=? AND node_id=? AND epoch=? AND state IN ('offered','running','cancel_pending')
		`, newLease, env.AttemptID, lc.nodeID, env.Epoch)
		if err != nil {
			return
		}
		if affected, err := res.RowsAffected(); err == nil && affected == 1 {
			_ = lc.send(protocol.Envelope{
				V: 1, Type: protocol.TypeLeaseGranted, MessageID: store.NewID("msg"),
				NodeID: lc.nodeID, AttemptID: env.AttemptID, Epoch: env.Epoch,
				Payload: mustRaw(protocol.LeaseGrantedPayload{LeaseUntil: newLease}),
			})
		}

	case protocol.TypeTaskProgress, protocol.TypeTaskResult:
		dup, err := g.commitTaskEvent(ctx, lc, env)
		if err != nil {
			return
		}
		_ = lc.send(protocol.Envelope{
			V: 1, Type: protocol.TypeAck, MessageID: store.NewID("msg"),
			AttemptID: env.AttemptID, Payload: mustRaw(protocol.AckPayload{AckSeq: env.Seq, Duplicate: dup, MessageID: env.MessageID}),
		})

	case protocol.TypeReconcileReport:
		var report protocol.ReconcileReportPayload
		if err := json.Unmarshal(env.Payload, &report); err != nil {
			return
		}
		resolutions := make([]protocol.ReconcileResolution, 0, len(report.Items))
		for _, item := range report.Items {
			resolutions = append(resolutions, g.reconcileItem(ctx, lc, item))
		}
		_ = lc.send(protocol.Envelope{
			V: 1, Type: protocol.TypeReconcileResolve, MessageID: store.NewID("msg"),
			NodeID: lc.nodeID, Payload: mustRaw(protocol.ReconcileResolvePayload{Resolutions: resolutions}),
		})
	}
}

// DispatchOfferAndStart sends task.offer, waits for task.accept, then delivers task.start with ephemeral secrets.
func (g *Gateway) DispatchOfferAndStart(ctx context.Context, nodeID, attemptID string, epoch int, offer protocol.TaskOfferPayload, start protocol.TaskStartPayload) error {
	g.mu.RLock()
	lc, ok := g.conns[nodeID]
	g.mu.RUnlock()
	if !ok {
		return ErrNodeOffline
	}

	po := &pendingOffer{nodeID: nodeID, epoch: epoch, ch: make(chan protocol.Envelope, 1)}
	g.mu.Lock()
	if _, exists := g.pendingOffers[attemptID]; exists {
		g.mu.Unlock()
		return store.ErrConflict
	}
	g.pendingOffers[attemptID] = po
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.pendingOffers, attemptID)
		g.mu.Unlock()
	}()

	if err := lc.send(protocol.Envelope{
		V: protocol.ProtocolVersion, Type: protocol.TypeTaskOffer, MessageID: store.NewID("msg"),
		NodeID: nodeID, Generation: lc.generation, AttemptID: attemptID, Epoch: epoch,
		Payload: mustRaw(offer),
	}); err != nil {
		return err
	}

	select {
	case resp := <-po.ch:
		if resp.Type == protocol.TypeTaskReject {
			return fmt.Errorf("agent rejected task: %s", string(resp.Payload))
		}
	case <-time.After(15 * time.Second):
		return errors.New("timed out waiting for agent task.accept")
	case <-ctx.Done():
		return ctx.Err()
	}

	// Send task.start with ephemeral secrets (never persisted in events table).
	return lc.send(protocol.Envelope{
		V: protocol.ProtocolVersion, Type: protocol.TypeTaskStart, MessageID: store.NewID("msg"),
		NodeID: nodeID, Generation: lc.generation, AttemptID: attemptID, Epoch: epoch,
		Payload: mustRaw(start),
	})
}

// CancelRemote sends task.cancel to a connected agent.
func (g *Gateway) CancelRemote(nodeID, attemptID string) error {
	g.mu.RLock()
	lc, ok := g.conns[nodeID]
	g.mu.RUnlock()
	if !ok {
		return ErrNodeOffline
	}
	return lc.send(protocol.Envelope{
		V: 1, Type: protocol.TypeTaskCancel, MessageID: store.NewID("msg"),
		NodeID: nodeID, Generation: lc.generation, AttemptID: attemptID,
	})
}

// RevokeNode increments node generation, marks revoked_at, and disconnects any active WebSocket session.
func (g *Gateway) RevokeNode(ctx context.Context, actorID, nodeID, reqID string) error {
	now := store.NowMillis()
	res, err := g.db.SQL.ExecContext(ctx, `
		UPDATE nodes SET generation = generation + 1, revoked_at = ? WHERE id = ?
	`, now, nodeID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	g.mu.Lock()
	if lc, ok := g.conns[nodeID]; ok {
		_ = lc.ws.Close()
		delete(g.conns, nodeID)
	}
	g.mu.Unlock()
	_ = g.db.RecordAudit(ctx, actorID, "node.revoke", nodeID, "allow", reqID)
	g.broadcast("node.revoked", map[string]any{"nodeId": nodeID})
	return nil
}

func (g *Gateway) IsOnline(nodeID string) bool {
	g.mu.RLock()
	_, ok := g.conns[nodeID]
	g.mu.RUnlock()
	return ok
}

func (g *Gateway) OnlineNodeIDs() []string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]string, 0, len(g.conns))
	for id := range g.conns {
		out = append(out, id)
	}
	return out
}

func mustRaw(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func writeGWError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": msg})
}
