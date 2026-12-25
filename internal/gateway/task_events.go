package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/ACnoway/duobei/internal/protocol"
	"github.com/ACnoway/duobei/internal/store"
)

// commitTaskEvent authorizes even retransmissions before acknowledging them.
// A result supplied by reconciliation follows the same path as a live result.
func (g *Gateway) commitTaskEvent(ctx context.Context, lc *liveConn, env protocol.Envelope) (bool, error) {
	if env.AttemptID == "" || env.Epoch <= 0 || env.Seq <= 0 {
		return false, store.ErrConflict
	}
	if strings.HasPrefix(env.AttemptID, "rc_") {
		return g.captureResult(ctx, lc, env)
	}
	var result protocol.TaskResultPayload
	var cb ResultCallback
	switch env.Type {
	case protocol.TypeTaskResult:
		if err := json.Unmarshal(env.Payload, &result); err != nil {
			return false, err
		}
		if result.Outcome == "" {
			return false, store.ErrConflict
		}
		env.Payload = mustRaw(result)
		g.mu.RLock()
		cb = g.onResult
		g.mu.RUnlock()
	case protocol.TypeTaskProgress:
	default:
		return false, store.ErrConflict
	}

	duplicate := false
	err := g.db.WithTx(ctx, func(tx *sql.Tx) error {
		var state string
		var kind sql.NullString
		if err := tx.QueryRowContext(ctx, `
			SELECT a.state, e.kind FROM attempts a
			JOIN nodes n ON n.id=a.node_id AND n.generation=? AND n.revoked_at IS NULL
			LEFT JOIN events e ON e.attempt_id=a.id AND e.local_seq=?
			WHERE a.id=? AND a.node_id=? AND a.epoch=?
		`, lc.generation, env.Seq, env.AttemptID, lc.nodeID, env.Epoch).Scan(&state, &kind); err != nil {
			return err
		}
		if kind.Valid {
			if kind.String != env.Type {
				return store.ErrConflict
			}
			duplicate = true
			return nil
		}
		switch state {
		case "offered", "running", "cancel_pending", "unknown":
		default:
			return store.ErrConflict
		}
		if cb != nil {
			// The optional result handler owns persistence and may need the DB connection.
			return nil
		}

		now := store.NowMillis()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO events(attempt_id, local_seq, kind, payload_json, created_at, sent_at)
			VALUES(?,?,?,?,?,?)
		`, env.AttemptID, env.Seq, env.Type, string(env.Payload), now, now); err != nil {
			return err
		}
		if env.Type == protocol.TypeTaskProgress {
			if err := requireOne(tx.ExecContext(ctx, `
				UPDATE attempts SET last_seq=MAX(last_seq, ?) WHERE id=? AND node_id=? AND epoch=?
			`, env.Seq, env.AttemptID, lc.nodeID, env.Epoch)); err != nil {
				return err
			}
			var msg struct {
				Message string `json:"message"`
			}
			if json.Unmarshal(env.Payload, &msg) == nil && msg.Message != "" {
				_, err := tx.ExecContext(ctx, `
					INSERT INTO attempt_logs(attempt_id, seq, level, message, created_at) VALUES(?,?, 'info', ?, ?)
				`, env.AttemptID, env.Seq, msg.Message, now)
				return err
			}
			return nil
		}

		state = "failed"
		if result.Outcome == "succeeded" {
			state = "succeeded"
		}
		// repo_holds references the attempt by primary key. Release only after
		// exactly one owned attempt has transitioned in this same transaction.
		if err := requireOne(tx.ExecContext(ctx, `
			UPDATE attempts SET state=?, last_seq=?, result_json=?
			WHERE id=? AND node_id=? AND epoch=?
		`, state, env.Seq, string(env.Payload), env.AttemptID, lc.nodeID, env.Epoch)); err != nil {
			return err
		}
		return store.ReleaseRepoHoldsTx(ctx, tx, env.AttemptID)
	})
	if err != nil || duplicate {
		return duplicate, err
	}
	if cb != nil {
		if err := cb(ctx, lc.nodeID, env.AttemptID, env.Seq, result); err != nil {
			return false, err
		}
	}
	if env.Type == protocol.TypeTaskResult {
		g.broadcast(env.Type, map[string]any{"attemptId": env.AttemptID, "outcome": result.Outcome, "snapshotId": result.SnapshotID})
	} else {
		g.broadcast(env.Type, map[string]any{"attemptId": env.AttemptID, "seq": env.Seq})
	}
	return false, nil
}

func requireOne(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return store.ErrConflict
	}
	return nil
}

func (g *Gateway) reconcileItem(ctx context.Context, lc *liveConn, item protocol.ReconcileItem) protocol.ReconcileResolution {
	resolution := protocol.ReconcileResolution{AttemptID: item.AttemptID, Action: "unknown_hold"}
	if item.AttemptID == "" || item.Epoch <= 0 {
		return resolution
	}
	switch item.State {
	case "finished":
		if item.Result == nil {
			return resolution
		}
		_, err := g.commitTaskEvent(ctx, lc, protocol.Envelope{
			Type: protocol.TypeTaskResult, AttemptID: item.AttemptID, Epoch: item.Epoch,
			Seq: item.LastSeq, Payload: mustRaw(item.Result),
		})
		if err != nil {
			return resolution
		}
		resolution.Action = "acked"
	case "accepted", "running": // v1 journals may still contain the pre-start accepted state.
		if err := requireOne(g.db.SQL.ExecContext(ctx, `
			UPDATE attempts SET state='running', lease_until=?
			WHERE id=? AND node_id=? AND epoch=? AND state IN ('unknown','running')
			AND EXISTS (SELECT 1 FROM nodes WHERE id=attempts.node_id AND generation=? AND revoked_at IS NULL)
		`, store.NowMillis()+90_000, item.AttemptID, lc.nodeID, item.Epoch, lc.generation)); err != nil {
			return resolution
		}
		resolution.Action = "continue"
	default:
		return resolution
	}
	resolution.AckSeq = item.LastSeq
	return resolution
}
