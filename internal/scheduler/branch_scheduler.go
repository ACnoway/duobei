package scheduler

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/ACnoway/duobei/internal/flow"
	"github.com/ACnoway/duobei/internal/outbound"
	"github.com/ACnoway/duobei/internal/store"
)

// EvaluateBranchAndPersist runs batch selection for due windows, records schedule_windows,
// protects selected replicas in `protections`, deduplicates `deliveries` (skipping unselected
// and already-delivered batches), and advances `cursor_at` atomically.
func EvaluateBranchAndPersist(
	ctx context.Context,
	db *store.DB,
	flowID string,
	rev int,
	stepID string,
	sourceRepoID string,
	targetRepoID string,
	rule flow.ScheduleSpec,
	tzName string,
	missedPolicy string,
	required bool,
	cursor time.Time,
	cutoff time.Time,
) ([]flow.SelectionDecision, error) {
	dueWindows, err := flow.ExpandDueWindows(rule, tzName, cursor, cutoff, 64)
	if err != nil || len(dueWindows) == 0 {
		return nil, err
	}

	// Load candidate batches from source repository
	rows, err := db.SQL.QueryContext(ctx, `
		SELECT b.id, b.captured_at, b.complete, r.id
		FROM batches b
		JOIN replicas r ON r.batch_id = b.id
		WHERE r.repo_id = ? AND b.complete = 1
		ORDER BY b.captured_at ASC, b.id ASC
	`, sourceRepoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var candidates []flow.BatchCandidate
	replicaByBatch := make(map[string]string)
	for rows.Next() {
		var c flow.BatchCandidate
		var complete int
		var rplID string
		if err := rows.Scan(&c.ID, &c.CapturedAt, &complete, &rplID); err != nil {
			continue
		}
		c.Complete = complete == 1
		candidates = append(candidates, c)
		replicaByBatch[c.ID] = rplID
	}

	decisions := flow.EvaluateCatchup(dueWindows, rule.Select, missedPolicy, tzName, candidates)
	now := store.NowMillis()
	reqInt := 0
	if required {
		reqInt = 1
	}

	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		for _, w := range dueWindows {
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO schedule_windows(flow_id, rev, step_id, window_key, start_at, end_at, state, created_at)
				VALUES(?,?,?,?,?,?, 'evaluated', ?)
			`, flowID, rev, stepID, w.WindowKey, w.StartMs, w.EndMs, now); err != nil {
				return err
			}
		}

		for _, dec := range decisions {
			for _, sel := range dec.Selected {
				// Deduplicate: do not overwrite an already-delivered or pending delivery.
				if _, err := tx.ExecContext(ctx, `
					INSERT OR IGNORE INTO deliveries(flow_id, rev, step_id, target_id, batch_id, state, output_id, required)
					VALUES(?,?,?,?,?,'pending',NULL,?)
				`, flowID, rev, stepID, targetRepoID, sel.ID, reqInt); err != nil {
					return err
				}
				if rplID, ok := replicaByBatch[sel.ID]; ok {
					if _, err := tx.ExecContext(ctx, `
						INSERT OR IGNORE INTO protections(id, replica_id, reason, ref_id, created_at)
						VALUES(?,?, 'branch_delivery', ?, ?)
					`, store.NewID("prt"), rplID, flowID+":"+stepID+":"+sel.ID, now); err != nil {
						return err
					}
				}
			}
			for _, sk := range dec.Skipped {
				if _, err := tx.ExecContext(ctx, `
					INSERT OR IGNORE INTO deliveries(flow_id, rev, step_id, target_id, batch_id, state, output_id, required)
					VALUES(?,?,?,?,?,'skipped',NULL,0)
				`, flowID, rev, stepID, targetRepoID, sk.ID); err != nil {
					return err
				}
			}
		}

		// Advance cursor only on commit
		lastFire := dueWindows[len(dueWindows)-1].FireAtMs
		_, err := tx.ExecContext(ctx, `
			UPDATE step_schedules SET cursor_at=? WHERE flow_id=? AND rev=? AND step_id=?
		`, lastFire, flowID, rev, stepID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return decisions, nil
}

// DispatchWebhook sends a JSON alert payload to all enabled matching webhook notifications and records delivery status.
func DispatchWebhook(ctx context.Context, db *store.DB, ownerID, eventKind, dedupeKey string, payload any) {
	rows, err := db.SQL.QueryContext(ctx, `
		SELECT id, target_url FROM notifications WHERE owner_id=? AND channel='webhook' AND enabled=1
	`, ownerID)
	if err != nil {
		return
	}
	type target struct {
		id  string
		url string
	}
	var targets []target
	for rows.Next() {
		var t target
		if rows.Scan(&t.id, &t.url) == nil {
			targets = append(targets, t)
		}
	}
	_ = rows.Close()

	bodyBytes, _ := json.Marshal(map[string]any{
		"event":     eventKind,
		"dedupeKey": dedupeKey,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"payload":   payload,
	})
	client := outbound.Client(8 * time.Second)

	for _, t := range targets {
		delivID := store.NewID("ntf")
		dk := t.id + ":" + dedupeKey
		now := store.NowMillis()
		res, err := db.SQL.ExecContext(ctx, `
			INSERT OR IGNORE INTO notification_deliveries(id, notification_id, dedupe_key, event_kind, payload_json, state, attempts, created_at)
			VALUES(?,?,?,?,?,'sending',1,?)
		`, delivID, t.id, dk, eventKind, string(bodyBytes), now)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue // deduplicated
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(bodyBytes))
		if err != nil {
			_, _ = db.SQL.ExecContext(ctx, `UPDATE notification_deliveries SET state='failed', last_error=? WHERE id=?`, "invalid webhook URL", delivID)
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			// Never persist the webhook secret embedded in a url.Error.
			_, _ = db.SQL.ExecContext(ctx, `UPDATE notification_deliveries SET state='failed', last_error=? WHERE id=?`, "webhook request failed", delivID)
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			_, _ = db.SQL.ExecContext(ctx, `UPDATE notification_deliveries SET state='delivered' WHERE id=?`, delivID)
		} else {
			_, _ = db.SQL.ExecContext(ctx, `UPDATE notification_deliveries SET state='failed', last_error=? WHERE id=?`,
				fmt.Sprintf("HTTP %d", resp.StatusCode), delivID)
		}
	}
}
