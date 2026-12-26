package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/flow"
	"github.com/ACnoway/duobei/internal/store"
)

var errUnsupportedSchedule = errors.New("目前仅支持本机在线采集定时，可附加直接复制分支，请检查设备、可写仓库、时区、定时规则及错过补跑设置（需选合为一次）")

func onlineCapture(cfg flow.CaptureConfig) bool {
	return len(cfg.Paths) > 0 && (cfg.Consistency == "" || cfg.Consistency == "online") && cfg.MaintenanceWindow == nil
}

func (r *Runner) validateCapturePaths(ctx context.Context, cfg flow.CaptureConfig, repo string) error {
	a := r.agentCfg
	if engine.IsRclone(repo) {
		if err := r.restic.CheckRemote(repo); err != nil {
			return err
		}
	} else if canon, err := agent.ValidateAllowedPath(repo, a.RepositoryRoots()); err != nil || canon != repo || !filepath.IsAbs(repo) {
		return agent.ErrPathNotAllowed
	}
	protected, err := r.db.LocalExclusions(ctx, "", "", a.LocalExclusions())
	if err != nil {
		return err
	}
	sources := a.CaptureRoots()
	for _, paths := range [][]string{cfg.Paths, cfg.SQLite} {
		for _, p := range paths {
			if _, err := agent.ValidateAllowedPath(p, sources); err != nil || !filepath.IsAbs(p) {
				return agent.ErrPathNotAllowed
			}
		}
		if err := agent.CheckNoOverlap(paths, protected); err != nil {
			return err
		}
	}
	return nil
}

// Advance strictly after the requested instant while preserving the interval
// or calendar phase. Captures skip to now; copy branches advance by window.
func nextScheduleTime(ruleJSON, defaultsJSON string, after time.Time, anchor int64) (int64, error) {
	var rule flow.ScheduleSpec
	var defaults flow.Defaults
	if json.Unmarshal([]byte(ruleJSON), &rule) != nil || json.Unmarshal([]byte(defaultsJSON), &defaults) != nil ||
		defaults.Timezone == "" || (defaults.Missed != "" && defaults.Missed != "merge") {
		return 0, errUnsupportedSchedule
	}
	if rule.Anchor == "" && (rule.Trigger == "interval" || rule.Trigger == "calendar") {
		rule.Anchor = time.UnixMilli(anchor).UTC().Format(time.RFC3339Nano)
	}
	list, err := flow.NextTriggers(rule, defaults.Timezone, after, 1)
	if err != nil || len(list) == 0 || list[0].FireAtMs <= after.UnixMilli() {
		return 0, errUnsupportedSchedule
	}
	return list[0].FireAtMs, nil
}

// SetCaptureEnabled arms the active version only. Repeating an enable request
// must not postpone an existing deadline. A pause discards only the capture deadline.
func (r *Runner) SetCaptureEnabled(ctx context.Context, owner, id string, rev int, enabled bool, now time.Time) error {
	var first any
	var capture, defaults string
	if enabled {
		var rule, config, repo string
		err := r.db.SQL.QueryRowContext(ctx, `SELECT t.step_id,s.rule_json,v.defaults_json,t.config_json,r.locator
			FROM flow_steps t JOIN step_schedules s USING(flow_id,rev,step_id)
			JOIN flow_versions v USING(flow_id,rev)
			JOIN nodes n ON n.id=t.runner_id AND n.is_local=1 AND n.revoked_at IS NULL
			JOIN repositories r ON r.id=t.target_id AND r.can_write=1 AND r.detached_at IS NULL
			JOIN endpoints e ON e.id=r.endpoint_id AND e.kind='node_local' AND e.node_id=n.id AND e.owner_id=n.owner_id
			JOIN credentials c ON c.id=r.secret_ref AND c.owner_id=n.owner_id AND c.revoked_at IS NULL
			WHERE t.flow_id=? AND t.rev=? AND n.owner_id=? AND t.op='capture' AND t.source_id IS NULL
			AND NOT EXISTS(SELECT 1 FROM step_dependencies d WHERE d.flow_id=t.flow_id AND d.rev=t.rev AND d.step_id=t.step_id)`, id, rev, owner).Scan(&capture, &rule, &defaults, &config, &repo)
		if errors.Is(err, sql.ErrNoRows) {
			return errUnsupportedSchedule
		}
		if err != nil {
			return err
		}
		var cfg flow.CaptureConfig
		if json.Unmarshal([]byte(config), &cfg) != nil || !onlineCapture(cfg) {
			return errUnsupportedSchedule
		}
		if len(cfg.Hooks) > 0 && !r.agentCfg.EnableScripts {
			return errCaptureScriptsDisabled
		}
		if err := r.validateCapturePaths(ctx, cfg, repo); err != nil {
			return errors.New("备份目录、SQLite 文件或仓库不在允许范围内，或者和系统目录重叠")
		}
		first, err = nextScheduleTime(rule, defaults, now, now.UnixMilli())
		if err != nil {
			return err
		}
	}
	return r.db.WithTx(ctx, func(tx *sql.Tx) error {
		if enabled {
			if err := r.armCopyPlan(ctx, tx, id, rev, capture, defaults, now); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE flows SET enabled=? WHERE id=? AND owner_id=? AND active_rev=?`, enabled, id, owner, rev)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return store.ErrConflict
		}
		_, err = tx.ExecContext(ctx, `UPDATE step_schedules SET next_at=?,dispatch_error=NULL
			WHERE flow_id=? AND rev=? AND armed_at IS NULL AND (NOT ? OR (step_id=? AND next_at IS NULL))`, first, id, rev, enabled, capture)
		return err
	})
}

type captureDue struct {
	id, owner, stepID, rule, defaults string
	rev                               int
	at, next                          int64
}

// Called in the same transaction as job creation and the repository hold.
func (d *captureDue) claim(ctx context.Context, tx *sql.Tx) error {
	res, err := tx.ExecContext(ctx, `UPDATE step_schedules SET cursor_at=next_at,next_at=?,dispatch_error=NULL
		WHERE flow_id=? AND rev=? AND step_id=? AND next_at=?
		AND EXISTS(SELECT 1 FROM flows WHERE id=? AND active_rev=? AND enabled=1)`,
		d.next, d.id, d.rev, d.stepID, d.at, d.id, d.rev)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return store.ErrConflict
	}
	return nil
}

// DispatchDueCaptures buffers candidates before starting jobs: the store has a
// single SQLite connection. Failed preflight/lock acquisition leaves next_at due.
func (r *Runner) DispatchDueCaptures(ctx context.Context, now time.Time) error {
	if !r.vault.IsUnlocked() {
		return nil
	}
	rows, err := r.db.SQL.QueryContext(ctx, `SELECT f.id,f.owner_id,s.rev,s.step_id,s.rule_json,v.defaults_json,s.next_at
		FROM step_schedules s JOIN flows f ON f.id=s.flow_id AND f.active_rev=s.rev
		JOIN flow_versions v ON v.flow_id=s.flow_id AND v.rev=s.rev
		JOIN flow_steps t ON t.flow_id=s.flow_id AND t.rev=s.rev AND t.step_id=s.step_id AND t.op='capture'
		WHERE f.enabled=1 AND s.next_at<=? AND (SELECT paused FROM system_state WHERE id=1)=0
		ORDER BY s.next_at,f.id`, now.UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	var due []captureDue
	for rows.Next() {
		var d captureDue
		if err := rows.Scan(&d.id, &d.owner, &d.rev, &d.stepID, &d.rule, &d.defaults, &d.at); err != nil {
			return err
		}
		due = append(due, d)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, d := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		d.next, err = nextScheduleTime(d.rule, d.defaults, now, d.at)
		if err == nil {
			key := fmt.Sprintf("schedule:%d:%d", d.rev, d.at)
			_, err = r.triggerCapture(ctx, d.owner, d.id, key, key, &d)
		}
		if err != nil {
			message := "启动备份失败，请检查目录权限、路径、密码和定时配置"
			if errors.Is(err, errCaptureScriptsDisabled) || errors.Is(err, flow.ErrInvalidHook) {
				message = err.Error()
			}
			if errors.Is(err, store.ErrConflict) || errors.Is(err, ErrNodeSlotExhausted) {
				message = "仓库或设备正忙，稍后会自动重试"
			}
			res, saveErr := r.db.SQL.ExecContext(ctx, `UPDATE step_schedules SET dispatch_error=?
				WHERE flow_id=? AND rev=? AND step_id=? AND next_at=? AND dispatch_error IS NOT ?`,
				message, d.id, d.rev, d.stepID, d.at, message)
			if saveErr != nil {
				return saveErr
			}
			if changed, _ := res.RowsAffected(); changed > 0 {
				r.notifyCapture()
			}
		}
	}
	return nil
}

func (r *Runner) RunCaptureClock(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	defer r.scheduled.Wait()
	for ctx.Err() == nil {
		now := time.Now()
		if err := r.EvaluateDueCopyWindows(ctx, now); err != nil && ctx.Err() == nil {
			log.Printf("[duobei] copy window scan failed: %v", err)
		}
		// A live capture cannot be reconstructed later. Give it the first
		// chance to claim the write lock before draining a copy backlog.
		if err := r.DispatchDueCaptures(ctx, now); err != nil && ctx.Err() == nil {
			log.Printf("[duobei] capture clock scan failed: %v", err)
		}
		if err := r.DispatchDueCopies(ctx); err != nil && ctx.Err() == nil {
			log.Printf("[duobei] copy clock scan failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
