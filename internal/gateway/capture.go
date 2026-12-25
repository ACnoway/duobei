package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"

	"github.com/ACnoway/duobei/internal/protocol"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

var fullID = regexp.MustCompile(`^[0-9a-f]{64}$`)

type Capture struct {
	protocol.CaptureProfile
	ID         string  `json:"id"`
	State      string  `json:"state"`
	CreatedAt  int64   `json:"createdAt"`
	FinishedAt *int64  `json:"finishedAt,omitempty"`
	SnapshotID *string `json:"snapshotId,omitempty"`
}

const captureColumns = `id,source,repo,native_id,state,created_at,finished_at,snapshot_id`

func (c *Capture) scan(row interface{ Scan(...any) error }) error {
	return row.Scan(&c.ID, &c.Source, &c.Repo, &c.NativeID, &c.State, &c.CreatedAt, &c.FinishedAt, &c.SnapshotID)
}

func (g *Gateway) RecentCaptures(ctx context.Context, owner, node string) ([]Capture, error) {
	rows, err := g.db.SQL.QueryContext(ctx, `SELECT `+captureColumns+` FROM remote_captures WHERE owner_id=? AND node_id=? ORDER BY created_at DESC,rowid DESC LIMIT 10`, owner, node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Capture{}
	for rows.Next() {
		var c Capture
		if err := c.scan(rows); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// The same authorization must still hold after the (potentially slow) offer.
// Profiles are assertions about the authenticated hello, never remote paths
// for the panel to open. A remote device is reserved exclusively in v1.
func authorizeCapture(ctx context.Context, tx *sql.Tx, lc *liveConn, owner string, p protocol.CaptureProfile) error {
	if lc == nil || lc.capture == nil || *lc.capture != p || !fullID.MatchString(p.NativeID) || p.Source == "" || p.Repo == "" {
		return store.ErrConflict
	}
	var caps, roles string
	err := tx.QueryRowContext(ctx, `SELECT n.capabilities_json,e.allowed_roles_json FROM nodes n
 JOIN enrollments e ON e.node_id=n.id AND e.owner_id=n.owner_id AND e.used_at IS NOT NULL
 JOIN device_sessions s ON s.node_id=n.id AND s.generation=n.generation
 WHERE n.id=? AND n.generation=? AND n.owner_id=? AND n.is_local=0 AND n.revoked_at IS NULL
 AND s.connection_id=? AND s.disconnected_at IS NULL AND n.max_concurrency>0
 AND EXISTS(SELECT 1 FROM system_state WHERE id=1 AND paused=0)
 AND NOT EXISTS(SELECT 1 FROM attempts WHERE node_id=n.id AND state IN ('offered','running','cancel_pending','unknown'))
 AND NOT EXISTS(SELECT 1 FROM repositories WHERE lower(native_id)=?)`, lc.nodeID, lc.generation, owner, lc.connID, p.NativeID).Scan(&caps, &roles)
	if err != nil {
		return err
	}
	var cfg struct {
		Capture *protocol.CaptureProfile `json:"capture"`
	}
	var allowed []string
	if json.Unmarshal([]byte(caps), &cfg) != nil || cfg.Capture == nil || *cfg.Capture != p || json.Unmarshal([]byte(roles), &allowed) != nil {
		return store.ErrConflict
	}
	for _, role := range []string{"source", "storage", "runner"} {
		if !slices.Contains(allowed, role) {
			return store.ErrConflict
		}
	}
	return nil
}

// DispatchCapture reserves exactly once. Only an offered row may transition
// to failed without a device result. Once running is committed, even a failed
// WriteJSON can mean that the device has started: retain both reservations.
func (g *Gateway) DispatchCapture(ctx context.Context, v *vault.Vault, owner, node, key, reqID string, p protocol.CaptureProfile) (Capture, error) {
	g.mu.RLock()
	lc := g.conns[node]
	g.mu.RUnlock()
	var c Capture
	var fresh bool
	err := v.WithEnvelopeTx(ctx, func(tx *vault.EnvelopeTx) error {
		err := c.scan(tx.QueryRowContext(ctx, `SELECT `+captureColumns+` FROM remote_captures WHERE owner_id=? AND node_id=? AND request_key=?`, owner, node, key))
		if err == nil {
			if c.CaptureProfile != p {
				return store.ErrConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := authorizeCapture(ctx, tx.Tx, lc, owner, p); err != nil {
			return err
		}
		c = Capture{CaptureProfile: p, ID: store.NewID("rc"), State: "offered", CreatedAt: store.NowMillis()}
		_, err = tx.ExecContext(ctx, `INSERT INTO remote_captures(id,owner_id,node_id,generation,connection_id,request_key,source,repo,native_id,state,created_at) VALUES(?,?,?,?,?,?,?,?,?,'offered',?)`, c.ID, owner, node, lc.generation, lc.connID, key, p.Source, p.Repo, p.NativeID, c.CreatedAt)
		if err != nil {
			return err
		}
		fresh = true
		_, err = tx.ExecContext(ctx, `INSERT INTO audit(actor,action,resource,decision,request_id,at) VALUES(?,'agent.capture',?,'allow',?,?)`, owner, c.ID, reqID, c.CreatedAt)
		return err
	})
	if err != nil {
		return Capture{}, err
	}
	if !fresh {
		return c, nil
	}
	offer := protocol.TaskOfferPayload{Op: protocol.CaptureOp, TargetID: p.NativeID}
	err = g.offer(ctx, lc, c.ID, 1, offer)
	// Serialize the final check and bounded write with revoke/replacement,
	// never holding SQLite, Vault or the global connection map over the wire.
	lock := g.sessionLock(node)
	lock.Lock()
	g.mu.RLock()
	current := g.conns[node] == lc
	g.mu.RUnlock()
	if !current {
		err = ErrNodeOffline
	}
	if err == nil {
		err = v.WithEnvelopeTx(ctx, func(tx *vault.EnvelopeTx) error {
			if err := authorizeCapture(ctx, tx.Tx, lc, owner, p); err != nil {
				return err
			}
			return requireOne(tx.ExecContext(ctx, `UPDATE remote_captures SET state='running' WHERE id=? AND state='offered' AND connection_id=?`, c.ID, lc.connID))
		})
	}
	if err != nil {
		_, err = g.db.SQL.ExecContext(context.Background(), `UPDATE remote_captures SET state='failed',finished_at=? WHERE id=? AND state='offered'`, store.NowMillis(), c.ID)
	} else {
		start := protocol.TaskStartPayload{Op: protocol.CaptureOp, Spec: mustRaw(p.NativeID)}
		if err = lc.send(protocol.Envelope{V: protocol.ProtocolVersion, Type: protocol.TypeTaskStart, MessageID: store.NewID("msg"), NodeID: node, Generation: lc.generation, AttemptID: c.ID, Epoch: 1, Payload: mustRaw(start)}); err != nil {
			_ = lc.ws.Close()
			_, err = g.db.SQL.ExecContext(context.Background(), `UPDATE remote_captures SET state='unknown' WHERE id=? AND state='running'`, c.ID)
		}
	}
	lock.Unlock()
	if err != nil {
		return c, err
	}
	err = c.scan(g.db.SQL.QueryRowContext(ctx, `SELECT `+captureColumns+` FROM remote_captures WHERE id=?`, c.ID))
	return c, err
}

// Capture receipts are not flow events. No free text, progress payloads or
// arbitrary result data go to SQLite, logs, SSE or the local restore index.
func (g *Gateway) captureResult(ctx context.Context, lc *liveConn, env protocol.Envelope) (bool, error) {
	var r protocol.TaskResultPayload
	if env.Epoch != 1 || env.Seq < 1 || env.Seq > 2 || env.Type != protocol.TypeTaskResult || json.Unmarshal(env.Payload, &r) != nil || r.Data != nil || r.SafeMessage != "" || r.RetryClass != "" {
		return false, store.ErrConflict
	}
	var snapshot *string
	switch {
	case r.Outcome == "succeeded" && r.Complete && r.ExitCode == 0 && fullID.MatchString(r.SnapshotID):
		snapshot = &r.SnapshotID
	case (r.Outcome == "failed" || r.Outcome == "unknown") && !r.Complete && r.ExitCode == -1 && r.SnapshotID == "":
	default:
		return false, store.ErrConflict
	}
	dup := false
	err := g.db.WithTx(ctx, func(tx *sql.Tx) error {
		var state, sid string
		var seq int
		err := tx.QueryRowContext(ctx, `SELECT c.state,c.last_seq,coalesce(c.snapshot_id,'') FROM remote_captures c
 JOIN nodes n ON n.id=c.node_id AND n.owner_id=c.owner_id AND n.generation=c.generation AND n.revoked_at IS NULL AND n.is_local=0
 JOIN device_sessions s ON s.node_id=n.id AND s.generation=n.generation AND s.disconnected_at IS NULL
 WHERE c.id=? AND c.node_id=? AND c.generation=? AND s.connection_id=?`, env.AttemptID, lc.nodeID, lc.generation, lc.connID).Scan(&state, &seq, &sid)
		if err != nil {
			return err
		}
		if state == r.Outcome && seq == env.Seq && sid == r.SnapshotID {
			dup = true
			return nil
		}
		if (state != "running" && state != "unknown") || seq != 0 {
			return store.ErrConflict
		}
		return requireOne(tx.ExecContext(ctx, `UPDATE remote_captures SET state=?,last_seq=?,snapshot_id=?,finished_at=CASE WHEN ?<>'unknown' THEN ? END WHERE id=? AND finished_at IS NULL`, r.Outcome, env.Seq, snapshot, r.Outcome, store.NowMillis(), env.AttemptID))
	})
	return dup, err
}
