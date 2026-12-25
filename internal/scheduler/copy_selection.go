package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/flow"
	"github.com/ACnoway/duobei/internal/store"
)

// Opt in explicitly. A prototype's rolling window or unsupported policy must
// never silently start transferring (or skipping) backups after an upgrade.
func supportedCopyRule(rule flow.ScheduleSpec, config string) bool {
	var cfg struct {
		Mode       string `json:"mode"`
		Obligation string `json:"obligation"`
	}
	dec := json.NewDecoder(strings.NewReader(config))
	dec.DisallowUnknownFields()
	if dec.Decode(&cfg) != nil || (cfg.Mode != "" && cfg.Mode != "online") {
		return false
	}
	obligation := cfg.Obligation
	switch rule.Trigger {
	case "on_success":
		return (rule.Select == "" || rule.Select == "all") && rule.SelectionWindow == "" &&
			(obligation == "" || obligation == "every")
	case "calendar":
		if rule.Seconds < 86400 || rule.Seconds%86400 != 0 {
			return false
		}
	case "interval", "cron":
	default:
		return false
	}
	switch rule.Select {
	case "all":
		return rule.SelectionWindow == "since_previous" && obligation == "every"
	case "latest_in_window":
		return rule.SelectionWindow == "since_previous" && obligation == "selected"
	case "last_per_day":
		return rule.SelectionWindow == "closed_days" && obligation == "selected"
	}
	return false
}

type copyClock struct {
	flowID, step, ruleJSON, defaultsJSON, config string
	rev                                          int
	armed, cursor, next                          int64
}

// EvaluateDueCopyWindows makes durable selections only. It does not call the
// repository driver, take a node slot, or advance a capture schedule.
func (r *Runner) EvaluateDueCopyWindows(ctx context.Context, now time.Time) error {
	if !r.vault.IsUnlocked() {
		return nil
	}
	rows, err := r.db.SQL.QueryContext(ctx, `SELECT s.flow_id,s.rev,s.step_id,s.rule_json,v.defaults_json,
		t.config_json,s.armed_at,s.cursor_at,s.next_at
		FROM step_schedules s JOIN flow_steps t USING(flow_id,rev,step_id)
		JOIN flow_versions v USING(flow_id,rev) JOIN flows f ON f.id=s.flow_id AND f.active_rev=s.rev
		WHERE t.op='replicate' AND f.enabled=1 AND s.next_at<=? AND s.armed_at IS NOT NULL
		AND (SELECT paused FROM system_state WHERE id=1)=0 ORDER BY s.next_at,s.flow_id,s.step_id`, now.UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	var due []copyClock
	for rows.Next() {
		var d copyClock
		if err := rows.Scan(&d.flowID, &d.rev, &d.step, &d.ruleJSON, &d.defaultsJSON, &d.config, &d.armed, &d.cursor, &d.next); err != nil {
			return err
		}
		due = append(due, d)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var failed error
	for _, d := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !r.vault.IsUnlocked() {
			break
		}
		err := d.evaluate(ctx, r.db, now)
		if errors.Is(err, store.ErrConflict) {
			continue // paused, superseded or claimed by a concurrent scan
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("copy selection %s v%d: %w", d.flowID, d.rev, err))
			const msg = "选版失败，已保留候选和原时点，请检查定时规则、源副本与数据库"
			res, saveErr := r.db.SQL.ExecContext(ctx, `UPDATE step_schedules SET dispatch_error=?
				WHERE flow_id=? AND rev=? AND step_id=? AND next_at=? AND dispatch_error IS NOT ?`, msg, d.flowID, d.rev, d.step, d.next, msg)
			if saveErr != nil {
				return errors.Join(failed, saveErr)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
		}
		r.notifyCapture()
	}
	return failed
}

func (d copyClock) evaluate(ctx context.Context, db *store.DB, now time.Time) error {
	var rule flow.ScheduleSpec
	var defaults flow.Defaults
	if json.Unmarshal([]byte(d.ruleJSON), &rule) != nil || json.Unmarshal([]byte(d.defaultsJSON), &defaults) != nil ||
		defaults.Timezone == "" || (defaults.Missed != "" && defaults.Missed != "merge") || !supportedCopyRule(rule, d.config) {
		return errCopyPlan
	}
	if rule.Anchor == "" && (rule.Trigger == "interval" || rule.Trigger == "calendar") {
		rule.Anchor = time.UnixMilli(d.armed).UTC().Format(time.RFC3339Nano)
	}
	const maxWindows = 64
	points, err := flow.NextTriggers(rule, defaults.Timezone, time.UnixMilli(d.cursor), maxWindows+1)
	if err != nil || len(points) == 0 || points[0].FireAtMs != d.next {
		return errCopyPlan
	}
	count := 0
	cursor := d.cursor
	for count < len(points) && count < maxWindows && points[count].FireAtMs <= now.UnixMilli() {
		if points[count].FireAtMs <= cursor {
			return errCopyPlan
		}
		cursor = points[count].FireAtMs
		count++
	}
	// Sparse cron expressions can exhaust the search horizon before 65 fires.
	var next int64
	if count < len(points) {
		next = points[count].FireAtMs
	} else {
		next, err = nextScheduleTime(d.ruleJSON, d.defaultsJSON, time.UnixMilli(cursor), d.armed)
		if err != nil {
			return err
		}
	}
	if count == 0 || next <= cursor {
		return errCopyPlan
	}
	return db.WithTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE step_schedules SET cursor_at=?,next_at=?,dispatch_error=NULL
			WHERE flow_id=? AND rev=? AND step_id=? AND next_at=? AND cursor_at=? AND armed_at=?
			AND EXISTS(SELECT 1 FROM flows f WHERE f.id=step_schedules.flow_id AND f.active_rev=step_schedules.rev AND f.enabled=1)
			AND (SELECT paused FROM system_state WHERE id=1)=0`, cursor, next, d.flowID, d.rev, d.step, d.next, d.cursor, d.armed)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return store.ErrConflict
		}
		candidates, err := d.candidates(ctx, tx, points[count-1].EndMs)
		if err != nil {
			return err
		}
		// A backwards clock correction can put a newly registered input
		// before the closed cursor. Reconcile without undoing earlier choices.
		for len(candidates) > 0 && candidates[0].CapturedAt < points[0].StartMs {
			if err := d.lateInput(ctx, tx, candidates[0], rule, defaults.Timezone); err != nil {
				return err
			}
			candidates = candidates[1:]
		}
		// Merge only the dispatch queue. Each missed window must still choose
		// its own last version. A boundary timestamp belongs to the next one.
		for _, w := range points[:count] {
			n := 0
			for n < len(candidates) && candidates[n].CapturedAt < w.EndMs {
				n++
			}
			if n == 0 {
				continue
			}
			decision := flow.SelectBatches(w, rule.Select, defaults.Timezone, candidates[:n])
			if len(decision.Selected)+len(decision.Skipped) != n {
				return errCopyPlan
			}
			if err := d.record(ctx, tx, decision); err != nil {
				return err
			}
			candidates = candidates[n:]
		}
		return nil
	})
}

// Scan only pinned inputs for this exact revision. Do not discover unrelated
// snapshots by repository or silently drop a candidate with a broken pin.
func (d copyClock) candidates(ctx context.Context, tx *sql.Tx, cutoff int64) ([]flow.BatchCandidate, error) {
	rows, err := tx.QueryContext(ctx, `SELECT b.id,b.captured_at,
		b.complete=1 AND b.flow_id=d.flow_id AND r.batch_id=b.id AND r.repo_id=t.source_id
		AND r.format='restic' AND r.state IN ('verified_upload','verified') AND d.target_id=t.target_id
		FROM deliveries d JOIN flow_steps t USING(flow_id,rev,step_id)
		JOIN batches b ON b.id=d.batch_id LEFT JOIN replicas r ON r.id=d.source_replica_id
		WHERE d.flow_id=? AND d.rev=? AND d.step_id=? AND d.state='waiting_window'
		AND d.source_replica_id IS NOT NULL AND b.captured_at<? ORDER BY b.captured_at,b.id`, d.flowID, d.rev, d.step, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []flow.BatchCandidate
	for rows.Next() {
		var b flow.BatchCandidate
		if err := rows.Scan(&b.ID, &b.CapturedAt, &b.Complete); err != nil {
			return nil, err
		}
		if !b.Complete {
			return nil, errors.New("invalid pinned input")
		}
		list = append(list, b)
	}
	return list, rows.Err()
}

func (d copyClock) record(ctx context.Context, tx *sql.Tx, decision flow.SelectionDecision) error {
	w := decision.Window
	key := fmt.Sprintf("copy:%d:%d", d.rev, w.FireAtMs)
	if err := replicationRow(tx.ExecContext(ctx, `INSERT INTO schedule_windows(flow_id,rev,step_id,window_key,start_at,end_at,state,created_at)
		VALUES(?,?,?,?,?,?,'evaluated',?)`, d.flowID, d.rev, d.step, key, w.StartMs, w.EndMs, store.NowMillis())); err != nil {
		return err
	}
	for _, input := range decision.Selected {
		if err := d.decide(ctx, tx, input.ID, true); err != nil {
			return err
		}
	}
	for _, input := range decision.Skipped {
		if err := d.decide(ctx, tx, input.ID, false); err != nil {
			return err
		}
	}
	return nil
}

func (d copyClock) decide(ctx context.Context, tx *sql.Tx, id string, selected bool) error {
	state := "skipped"
	if selected {
		state = "pending"
	}
	return replicationRow(tx.ExecContext(ctx, `UPDATE deliveries SET state=?, required=?
		WHERE flow_id=? AND rev=? AND step_id=? AND batch_id=? AND state='waiting_window' AND required=1 AND source_replica_id IS NOT NULL`,
		state, selected, d.flowID, d.rev, d.step, id))
}

// A late input is selected only if no later pinned input in the same closed
// window already wins. Previously dispatched copies are never withdrawn.
func (d copyClock) lateInput(ctx context.Context, tx *sql.Tx, b flow.BatchCandidate, rule flow.ScheduleSpec, zone string) error {
	if rule.Select == "all" {
		return d.decide(ctx, tx, b.ID, true)
	}
	at := time.UnixMilli(b.CapturedAt)
	var end int64
	if rule.Select == "last_per_day" {
		loc, err := flow.ParseTimezone(zone)
		if err != nil {
			return err
		}
		y, m, day := at.In(loc).Date()
		end = time.Date(y, m, day+1, 0, 0, 0, 0, loc).UnixMilli()
	} else {
		points, err := flow.NextTriggers(rule, zone, at, 1)
		if err != nil || len(points) == 0 {
			return errCopyPlan
		}
		end = points[0].EndMs
	}
	var newer bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM deliveries d JOIN batches b ON b.id=d.batch_id
		WHERE d.flow_id=? AND d.rev=? AND d.step_id=? AND d.source_replica_id IS NOT NULL
		AND (b.captured_at,b.id)>(?,?) AND b.captured_at<?)`, d.flowID, d.rev, d.step, b.CapturedAt, b.ID, end).Scan(&newer); err != nil {
		return err
	}
	return d.decide(ctx, tx, b.ID, !newer)
}
