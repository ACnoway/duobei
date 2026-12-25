package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"time"

	"github.com/ACnoway/duobei/internal/flow"
	"github.com/ACnoway/duobei/internal/store"
)

var errCopyPlan = errors.New("自动复制仅支持同一本机的不同可写硬盘仓库；每个复制步骤须直接依赖采集、从采集目标读取，并选择支持的复制频率与选版策略")

// Check the entire immutable revision before arming its one capture clock.
// A missing schedule, runner or repository must not silently drop a branch.
func (r *Runner) armCopyPlan(ctx context.Context, tx *sql.Tx, id string, rev int, capture, defaults string, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT t.step_id,s.rule_json,t.config_json,src.locator,dst.locator,
		coalesce(src.native_id,''),coalesce(dst.native_id,''),s.armed_at IS NOT NULL,
		(t.op='replicate' AND c.id IS NOT NULL AND t.runner_id=a.runner_id AND t.source_id=a.target_id AND e.node_id=a.runner_id
		 AND (SELECT count(*) FROM step_dependencies d WHERE d.flow_id=t.flow_id AND d.rev=t.rev AND d.step_id=t.step_id)=1
		 AND EXISTS(SELECT 1 FROM step_dependencies d WHERE d.flow_id=t.flow_id AND d.rev=t.rev AND d.step_id=t.step_id AND d.requires_id=a.step_id))
		FROM flow_steps a JOIN flows f ON f.id=a.flow_id
		JOIN flow_steps t ON t.flow_id=a.flow_id AND t.rev=a.rev AND t.step_id<>a.step_id
		LEFT JOIN step_schedules s ON s.flow_id=t.flow_id AND s.rev=t.rev AND s.step_id=t.step_id
		LEFT JOIN repositories src ON src.id=a.target_id
		LEFT JOIN repositories dst ON dst.id=t.target_id AND dst.can_write=1 AND dst.detached_at IS NULL
		LEFT JOIN endpoints e ON e.id=dst.endpoint_id AND e.kind='node_local' AND e.owner_id=f.owner_id
		LEFT JOIN credentials c ON c.id=dst.secret_ref AND c.owner_id=f.owner_id AND c.revoked_at IS NULL
		WHERE a.flow_id=? AND a.rev=? AND a.step_id=?`, id, rev, capture)
	if err != nil {
		return err
	}
	defer rows.Close()
	targets := map[string]bool{}
	clocks := map[string]int64{}
	for rows.Next() {
		var step, rule, config, sourcePath, targetPath, sourceID, targetID string
		var armed, direct bool
		if err := rows.Scan(&step, &rule, &config, &sourcePath, &targetPath, &sourceID, &targetID, &armed, &direct); err != nil {
			return errCopyPlan
		}
		var schedule flow.ScheduleSpec
		if !direct || targets[targetID] || sourceID == "" || targetID == "" || sourceID == targetID ||
			json.Unmarshal([]byte(rule), &schedule) != nil || !supportedCopyRule(schedule, config) ||
			r.validateCopyPaths(sourcePath, targetPath) != nil {
			return errCopyPlan
		}
		targets[targetID] = true
		if schedule.Trigger != "on_success" && !armed {
			first, err := nextScheduleTime(rule, defaults, time.UnixMilli(now.UnixMilli()), now.UnixMilli())
			if err != nil {
				return errCopyPlan
			}
			clocks[step] = first
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for step, first := range clocks {
		// Preserve both the original anchor and any outstanding deadline on resume.
		if err := replicationRow(tx.ExecContext(ctx, `UPDATE step_schedules SET armed_at=?,cursor_at=?,next_at=?,dispatch_error=NULL
			WHERE flow_id=? AND rev=? AND step_id=? AND armed_at IS NULL`, now.UnixMilli(), now.UnixMilli(), first, id, rev, step)); err != nil {
			return err
		}
	}
	return nil
}

// Only scheduled runs can enqueue. The reserved trigger prefix cannot be
// supplied by the manual API. Pin inputs even if paused during the capture.
func queueCopies(ctx context.Context, tx *sql.Tx, run, batch, replica string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO deliveries(flow_id,rev,step_id,target_id,batch_id,state,required,source_replica_id)
		SELECT t.flow_id,t.rev,t.step_id,t.target_id,?,
		CASE WHEN json_extract(s.rule_json,'$.trigger')='on_success' THEN 'pending' ELSE 'waiting_window' END,1,? FROM flow_runs f
		JOIN flow_steps t ON t.flow_id=f.flow_id AND t.rev=f.rev AND t.op='replicate'
		LEFT JOIN step_schedules s ON s.flow_id=t.flow_id AND s.rev=t.rev AND s.step_id=t.step_id
		WHERE f.id=? AND f.trigger_key GLOB 'schedule:*'`, batch, replica, run)
	return err
}

// The scan is only a hint. Check the revision and pause flags again in the
// transaction that takes both locks. A bound manual retry must use the same
// input and online mode, even if the operator has published a newer version.
func (p *replication) claimDelivery(ctx context.Context, tx *sql.Tx) (string, error) {
	var input string
	err := tx.QueryRowContext(ctx, `UPDATE deliveries SET state='transferring',retry_at=NULL,
		retry_count=retry_count+CASE WHEN ?=1 AND state='failed' THEN 1 ELSE 0 END
		WHERE flow_id=? AND rev=? AND step_id=? AND target_id=? AND batch_id=?
		AND source_replica_id IS NOT NULL AND required=1
		AND (SELECT paused FROM system_state WHERE id=1)=0
		AND EXISTS(SELECT 1 FROM flows f WHERE f.id=deliveries.flow_id AND f.owner_id=?
			AND ((?=1 AND f.active_rev=deliveries.rev AND f.enabled=1 AND
				(deliveries.state='pending' OR (deliveries.state='failed' AND retry_at<=? AND retry_count<?)))
			OR (?=0 AND (deliveries.state='failed' OR (?=0 AND (deliveries.state='pending' OR
				(deliveries.state='waiting_window' AND f.active_rev<>deliveries.rev)))))))
		RETURNING source_replica_id,retry_count`, p.automatic, p.FlowID, p.FlowRev, p.StepID, p.TargetRepoID, p.BatchID,
		p.owner, p.automatic, store.NowMillis(), p.retryLimit, p.automatic, p.RetryFailedOnly).Scan(&input, &p.retryCount)
	if errors.Is(err, sql.ErrNoRows) {
		if p.automatic || p.RetryFailedOnly {
			return "", store.ErrConflict
		}
		// Never let a manual request with a different rev overwrite a pinned
		// delivery via the legacy UPSERT (its primary key excludes rev).
		var pinned bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM deliveries d JOIN flows f ON f.id=d.flow_id
			WHERE d.flow_id=? AND d.step_id=? AND d.target_id=? AND d.batch_id=? AND f.owner_id=?
			AND d.source_replica_id IS NOT NULL)`, p.FlowID, p.StepID, p.TargetRepoID, p.BatchID, p.owner).Scan(&pinned); err != nil {
			return "", err
		}
		if pinned {
			return "", store.ErrConflict
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if input == "" || p.Mode == "archive" {
		return "", store.ErrConflict
	}
	return input, nil
}

// Try the oldest eligible input on each branch. Buffer before claiming: SQLite
// uses one connection. A blocked destination must not starve other branches.
func (r *Runner) DispatchDueCopies(ctx context.Context) error {
	if !r.vault.IsUnlocked() {
		return nil
	}
	rows, err := r.db.SQL.QueryContext(ctx, `SELECT owner_id,flow_id,rev,step_id,batch_id,source_id,target_id,defaults_json FROM (
		SELECT f.owner_id,d.flow_id,d.rev,d.step_id,d.batch_id,t.source_id,d.target_id,b.captured_at,v.defaults_json,
		row_number() OVER (PARTITION BY d.flow_id,d.step_id ORDER BY b.captured_at,b.id) AS pos
		FROM deliveries d JOIN flows f ON f.id=d.flow_id AND f.active_rev=d.rev AND f.enabled=1
		JOIN flow_versions v ON v.flow_id=d.flow_id AND v.rev=d.rev
		JOIN flow_steps t ON t.flow_id=d.flow_id AND t.rev=d.rev AND t.step_id=d.step_id
		JOIN batches b ON b.id=d.batch_id AND b.flow_id=d.flow_id
		WHERE (d.state='pending' OR (d.state='failed' AND d.retry_at<=?)) AND d.source_replica_id IS NOT NULL AND (SELECT paused FROM system_state WHERE id=1)=0
	) WHERE pos=1 ORDER BY captured_at,batch_id,step_id`, store.NowMillis())
	if err != nil {
		return err
	}
	defer rows.Close()
	var due []*replication
	for rows.Next() {
		p := &replication{automatic: true}
		p.Mode = "online"
		var raw string
		var defaults flow.Defaults
		if err := rows.Scan(&p.owner, &p.FlowID, &p.FlowRev, &p.StepID, &p.BatchID, &p.SourceRepoID, &p.TargetRepoID, &raw); err != nil {
			return err
		}
		// Only this revision's explicit copy budget applies. Legacy retries is unrelated.
		if json.Unmarshal([]byte(raw), &defaults) == nil && defaults.CopyRetries > 0 && defaults.CopyRetries <= flow.MaxCopyRetries {
			p.retryLimit = defaults.CopyRetries
		}
		due = append(due, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range due {
		if !r.vault.IsUnlocked() {
			break
		}
		err := r.db.WithTx(ctx, func(tx *sql.Tx) error { return p.claim(ctx, tx, r.locks) })
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !errors.Is(err, store.ErrConflict) && !errors.Is(err, ErrNodeSlotExhausted) && !errors.Is(err, store.ErrNotFound) {
				log.Printf("[duobei] cannot claim copy for %s: %v", p.BatchID, err)
			}
			continue
		}
		r.notifyCapture()
		r.scheduled.Add(1)
		go func() {
			defer r.scheduled.Done()
			defer r.notifyCapture()
			if _, err := p.runClaimed(ctx, r); err != nil {
				log.Printf("[duobei] automatic copy failed: run=%s batch=%s", p.run, p.BatchID)
			}
		}()
	}
	return nil
}
