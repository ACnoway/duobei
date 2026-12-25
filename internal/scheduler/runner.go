package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/flow"
	"github.com/ACnoway/duobei/internal/hooks"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

type Runner struct {
	db       *store.DB
	vault    *vault.Vault
	restic   *engine.ResticEngine
	agentCfg agent.Config

	mu        sync.Mutex
	cancels   map[string]context.CancelFunc
	locks     *LockManager
	scheduled sync.WaitGroup
	changed   func()
}

func NewRunner(db *store.DB, v *vault.Vault, restic *engine.ResticEngine, cfg agent.Config) *Runner {
	return &Runner{
		db:       db,
		vault:    v,
		restic:   restic,
		agentCfg: cfg,
		cancels:  make(map[string]context.CancelFunc),
		locks:    NewLockManager(),
	}
}

// SetCaptureNotifier is configured once before serving requests. The event is
// an invalidation hint; clients re-fetch only data they are authorized to see.
func (r *Runner) SetCaptureNotifier(fn func()) {
	r.changed = fn
}

func (r *Runner) notifyCapture() {
	if r.changed != nil {
		r.changed()
	}
}

type RunTriggerResult struct {
	JobID     string `json:"jobId"`
	RunID     string `json:"runId"`
	StepRunID string `json:"stepRunId"`
	AttemptID string `json:"attemptId"`
	FlowRev   int    `json:"flowRev"`
}

type RestoreRequest struct {
	RepoID     string `json:"repoId"`
	SnapshotID string `json:"snapshotId"`
	ReplicaID  string `json:"replicaId,omitempty"`
	TargetDir  string `json:"targetDir"`
}

// TriggerManualCapture starts a P1 single-step local capture run against the pinned flow revision.
func (r *Runner) TriggerManualCapture(ctx context.Context, actorID, flowID, triggerKey, requestID string) (*RunTriggerResult, error) {
	if strings.HasPrefix(triggerKey, "schedule:") || strings.HasPrefix(triggerKey, "on_success:") {
		return nil, errors.New("reserved schedule trigger key")
	}
	return r.triggerCapture(ctx, actorID, flowID, triggerKey, requestID, nil)
}

func (r *Runner) triggerCapture(ctx context.Context, actorID, flowID, triggerKey, requestID string, due *captureDue) (*RunTriggerResult, error) {
	if !r.vault.IsUnlocked() {
		return nil, vault.ErrVaultLocked
	}

	var (
		ownerID   string
		activeRev sql.NullInt64
	)
	if err := r.db.SQL.QueryRowContext(ctx, `SELECT owner_id, active_rev FROM flows WHERE id=?`, flowID).Scan(&ownerID, &activeRev); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, store.ErrNotFound
		}
		return nil, err
	}
	if ownerID != actorID {
		return nil, errors.New("forbidden")
	}
	if !activeRev.Valid {
		return nil, errors.New("flow has no active version")
	}
	rev := int(activeRev.Int64)
	if due != nil && rev != due.rev {
		return nil, store.ErrConflict
	}

	// Load capture step for this pinned revision.
	var (
		stepID     string
		runnerID   string
		targetID   sql.NullString
		configJSON string
	)
	err := r.db.SQL.QueryRowContext(ctx, `
		SELECT step_id, runner_id, target_id, config_json
		FROM flow_steps WHERE flow_id=? AND rev=? AND op='capture' LIMIT 1
	`, flowID, rev).Scan(&stepID, &runnerID, &targetID, &configJSON)
	if err != nil {
		return nil, fmt.Errorf("load capture step: %w", err)
	}
	if !targetID.Valid {
		return nil, errors.New("capture step missing target repository")
	}

	// Verify target repository permissions (cannot write to read-only or detached repo).
	var (
		repoLocator string
		secretRef   sql.NullString
		canWrite    int
		detachedAt  sql.NullInt64
	)
	err = r.db.SQL.QueryRowContext(ctx, `
		SELECT locator, secret_ref, can_write, detached_at FROM repositories WHERE id=?
	`, targetID.String).Scan(&repoLocator, &secretRef, &canWrite, &detachedAt)
	if err != nil {
		return nil, fmt.Errorf("load target repository: %w", err)
	}
	if detachedAt.Valid {
		return nil, errors.New("target repository is detached")
	}
	if canWrite == 0 {
		_ = r.db.RecordAudit(ctx, actorID, "flow.run", targetID.String, "deny:repo_read_only", requestID)
		return nil, errors.New("forbidden: target repository is read-only (canWrite=false)")
	}
	if !secretRef.Valid {
		return nil, errors.New("target repository missing password credential reference")
	}

	var capCfg flow.CaptureConfig
	if err := json.Unmarshal([]byte(configJSON), &capCfg); err != nil {
		return nil, fmt.Errorf("parse capture config: %w", err)
	}

	if len(capCfg.Hooks) > 0 {
		if !r.agentCfg.EnableScripts {
			return nil, errCaptureScriptsDisabled
		}
		if !onlineCapture(capCfg) {
			return nil, flow.ErrInvalidHook
		}
	}
	if due != nil && (stepID != due.stepID || !onlineCapture(capCfg)) {
		return nil, errUnsupportedSchedule
	}
	if err := r.validateCapturePaths(ctx, capCfg, repoLocator); err != nil {
		return nil, err
	}
	if !r.vault.IsUnlocked() {
		return nil, vault.ErrVaultLocked
	}

	if triggerKey == "" {
		triggerKey = "manual:" + store.NewID("trg")
	}

	runID := store.NewID("run")
	stepRunID := store.NewID("sr")
	attemptID := store.NewID("att")
	jobID := store.NewID("job")
	now := store.NowMillis()

	err = r.db.WithTx(ctx, func(tx *sql.Tx) error {
		// Recheck the exact runner, repository and credential at the write boundary.
		var allowed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM flows f
			JOIN nodes n ON n.owner_id=f.owner_id AND n.id=? AND n.is_local=1 AND n.revoked_at IS NULL
			JOIN endpoints e ON e.owner_id=f.owner_id AND e.kind='node_local' AND e.node_id=n.id
			JOIN repositories r ON r.endpoint_id=e.id AND r.id=? AND r.locator=? AND r.secret_ref=?
			JOIN credentials c ON c.id=r.secret_ref AND c.owner_id=f.owner_id AND c.revoked_at IS NULL
			WHERE f.id=? AND f.owner_id=? AND f.active_rev=? AND r.can_write=1 AND r.detached_at IS NULL
			AND (SELECT paused FROM system_state WHERE id=1)=0)`, runnerID, targetID.String, repoLocator,
			secretRef.String, flowID, actorID, rev).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return errors.New("forbidden: local capture resources unavailable or dispatch paused")
		}
		if len(capCfg.Hooks) > 0 {
			var steps int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM flow_steps WHERE flow_id=? AND rev=?`, flowID, rev).Scan(&steps); err != nil {
				return err
			}
			if steps != 1 {
				return flow.ErrInvalidHook
			}
			if err := flow.CheckHooks(ctx, tx, actorID, runnerID, capCfg.Hooks); err != nil {
				return err
			}
		}
		if due != nil {
			if err := due.claim(ctx, tx); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO flow_runs(id, flow_id, rev, trigger_key, state, started_at)
			VALUES(?,?,?,?, 'running', ?)
		`, runID, flowID, rev, triggerKey, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO step_runs(id, run_id, flow_id, rev, step_id, state, available_at)
			VALUES(?,?,?,?,?,'running',?)
		`, stepRunID, runID, flowID, rev, stepID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO attempts(id, step_run_id, attempt_no, node_id, epoch, lease_until, last_seq, state)
			VALUES(?,?,1,?,1,?,0,'running')
		`, attemptID, stepRunID, runnerID, now+90_000); err != nil {
			return err
		}
		if err := r.locks.AcquireOrderedTx(ctx, tx, attemptID, runnerID, map[string]string{targetID.String: "W"}); err != nil {
			return err
		}
		payload, _ := json.Marshal(map[string]any{"runId": runID, "stepRunId": stepRunID, "attemptId": attemptID, "flowRev": rev})
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO events(attempt_id, local_seq, kind, payload_json, created_at)
			VALUES(?, 0, 'task.dispatched', ?, ?)
		`, attemptID, string(payload), now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO jobs(id, kind, state, ref_id, payload_json, created_at, updated_at)
			VALUES(?, 'capture', 'running', ?, ?, ?, ?)
		`, jobID, runID, string(payload), now, now); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	_ = r.db.RecordAudit(ctx, actorID, "flow.run", runID, "allow", requestID)

	parent := context.Background()
	if due != nil {
		parent = ctx
		r.scheduled.Add(1)
	}
	runCtx, cancel := context.WithCancel(parent)
	r.mu.Lock()
	r.cancels[attemptID] = cancel
	r.mu.Unlock()

	r.notifyCapture()
	go func() {
		if due != nil {
			defer r.scheduled.Done()
		}
		defer r.notifyCapture()
		r.executeCapture(runCtx, jobID, flowID, runID, stepRunID, attemptID, targetID.String, repoLocator, secretRef.String, capCfg)
	}()

	return &RunTriggerResult{
		JobID:     jobID,
		RunID:     runID,
		StepRunID: stepRunID,
		AttemptID: attemptID,
		FlowRev:   rev,
	}, nil
}

func (r *Runner) executeCapture(ctx context.Context, jobID, flowID, runID, stepRunID, attemptID, repoID, repoPath, secretRef string, capCfg flow.CaptureConfig) {
	defer func() {
		r.mu.Lock()
		if cancel, ok := r.cancels[attemptID]; ok {
			cancel()
			delete(r.cancels, attemptID)
		}
		r.mu.Unlock()
	}()

	logSeq := 0
	writeLog := func(level, msg string) {
		logSeq++
		_, _ = r.db.SQL.ExecContext(context.Background(), `
			INSERT OR IGNORE INTO attempt_logs(attempt_id, seq, level, message, created_at)
			VALUES(?,?,?,?,?)
		`, attemptID, logSeq, level, msg, store.NowMillis())
	}

	res := r.performCapture(ctx, flowID, runID, attemptID, repoID, repoPath, secretRef, capCfg, writeLog)
	markFailed := func(message string) {
		// Failure after a completed backup must not discard or downgrade its snapshot.
		if res.Outcome == "succeeded" {
			res.Outcome = "failed"
			res.RetryClass = "hook_failed"
			res.SafeMessage = message
		}
	}
	if ref, ok := capCfg.Hooks["post_success"]; ok && res.Outcome == "succeeded" && res.Complete {
		if !r.runCaptureHook(ctx, attemptID, "post_success", ref, writeLog) {
			markFailed("备份成功后脚本失败，快照已保留")
		}
	}
	if ref, ok := capCfg.Hooks["finally"]; ok {
		if !r.runCaptureHook(context.WithoutCancel(ctx), attemptID, "finally", ref, writeLog) {
			markFailed("收尾脚本失败，快照已保留")
		}
	}
	if err := r.CommitCaptureResult(context.Background(), jobID, flowID, runID, stepRunID, attemptID, repoID, 1, res); err != nil {
		log.Printf("[duobei] cannot commit capture %s; check result and retained holds: %v", runID, err)
	}
}

func (r *Runner) performCapture(ctx context.Context, flowID, runID, attemptID, repoID, repoPath, secretRef string, capCfg flow.CaptureConfig, writeLog func(string, string)) *engine.BackupResult {
	passBytes, err := r.vault.DecryptCredential(context.Background(), secretRef)
	if err != nil {
		writeLog("error", "failed to decrypt repository password: "+err.Error())
		return &engine.BackupResult{
			Outcome:     "failed",
			Complete:    false,
			ExitCode:    -1,
			RetryClass:  "vault_error",
			SafeMessage: "unable to decrypt repository credential",
		}
	}
	password := string(passBytes)
	if pre, ok := capCfg.Hooks["pre"]; ok {
		if !r.runCaptureHook(ctx, attemptID, "pre", pre, writeLog) {
			class := "hook_failed"
			if ctx.Err() != nil {
				class = "cancelled"
			}
			return &engine.BackupResult{Outcome: "failed", ExitCode: -1, RetryClass: class, SafeMessage: "备份前脚本失败，未执行采集"}
		}
		if err := r.validateCapturePaths(ctx, capCfg, repoPath); err != nil {
			return &engine.BackupResult{Outcome: "failed", ExitCode: -1, RetryClass: "invalid_path", SafeMessage: "脚本执行后目录校验失败，未执行采集"}
		}
	}

	// Handle optional maintenance window stop/start with independent detached watchdog.
	var watchdogStatePath string
	var stoppedState *hooks.WatchdogState
	if capCfg.Consistency == "maintenance" && capCfg.MaintenanceWindow != nil && capCfg.MaintenanceWindow.Enabled {
		win := *capCfg.MaintenanceWindow
		if len(win.DockerContainers) > 0 && !r.agentCfg.EnableDocker {
			writeLog("error", hooks.ErrServiceControlDisabled.Error())
			return &engine.BackupResult{
				Outcome:     "failed",
				Complete:    false,
				ExitCode:    -1,
				RetryClass:  "docker_disabled",
				SafeMessage: hooks.ErrServiceControlDisabled.Error(),
			}
		}
		if _, err := hooks.CheckWindow(win, time.Now()); err != nil {
			writeLog("error", "maintenance window check failed: "+err.Error())
			return &engine.BackupResult{
				Outcome:     "failed",
				Complete:    false,
				ExitCode:    -1,
				RetryClass:  "outside_maintenance_window",
				SafeMessage: err.Error(),
			}
		}
		if len(win.DockerContainers) > 0 {
			running, err := hooks.SnapshotRunningDocker(ctx, win.DockerContainers)
			if err != nil {
				writeLog("error", "failed inspecting docker containers: "+err.Error())
				return &engine.BackupResult{
					Outcome:     "failed",
					Complete:    false,
					ExitCode:    -1,
					RetryClass:  "docker_inspect_failed",
					SafeMessage: err.Error(),
				}
			}
			if len(running) > 0 {
				maxDown := win.MaxDowntimeSeconds
				if maxDown <= 0 {
					maxDown = 120
				}
				nowMs := store.NowMillis()
				st := hooks.WatchdogState{
					AttemptID:       attemptID,
					AgentPID:        os.Getpid(),
					StoppedServices: running,
					Kind:            "docker",
					StoppedAt:       nowMs,
					DeadlineAt:      nowMs + int64(maxDown)*1000,
					HealthCheckURL:  win.HealthCheckURL,
				}
				watchdogStatePath = filepath.Join(r.agentCfg.WorkDir, "recovery-"+attemptID+".json")
				if _, err := hooks.StartIndependentWatchdog(r.agentCfg.BinaryPath, watchdogStatePath, st); err != nil {
					writeLog("error", "failed starting independent watchdog: "+err.Error())
					return &engine.BackupResult{
						Outcome:     "failed",
						Complete:    false,
						ExitCode:    -1,
						RetryClass:  "watchdog_failed",
						SafeMessage: err.Error(),
					}
				}
				stoppedState = &st
				writeLog("info", fmt.Sprintf("stopping %d running container(s) under watchdog protection", len(running)))
				if err := hooks.StopDockerContainers(ctx, running); err != nil {
					writeLog("error", "stop containers failed: "+err.Error())
					_ = hooks.RecoverServices(context.Background(), stoppedState)
					stoppedState.Recovered = true
					stoppedState.RecoveredAt = store.NowMillis()
					stoppedState.RecoveredBy = "agent:stop_error"
					_ = hooks.WriteState(watchdogStatePath, *stoppedState)
					return &engine.BackupResult{
						Outcome:     "failed",
						Complete:    false,
						ExitCode:    -1,
						RetryClass:  "docker_stop_failed",
						SafeMessage: err.Error(),
					}
				}
			}
		}
	}

	cacheDir := filepath.Join(r.agentCfg.WorkDir, "cache", repoID)
	batchTag := "duobei-run:" + runID

	writeLog("info", fmt.Sprintf("starting restic backup of %d path(s) to repository %s", len(capCfg.Paths), repoID))
	res, runErr := r.restic.Backup(ctx, engine.BackupSpec{
		RepoPath:    repoPath,
		Password:    password,
		CacheDir:    cacheDir,
		WorkDir:     r.agentCfg.WorkDir,
		Paths:       capCfg.Paths,
		Excludes:    capCfg.Excludes,
		Tags:        []string{batchTag, "duobei-flow:" + flowID},
		SQLitePaths: capCfg.SQLite,
	}, func(p engine.Progress) {
		if p.Message != "" {
			writeLog("info", p.Message)
		}
	})

	// Always recover stopped containers immediately after local capture finishes (even on failure).
	if stoppedState != nil {
		recErr := hooks.RecoverServices(context.Background(), stoppedState)
		stoppedState.Recovered = true
		stoppedState.RecoveredAt = store.NowMillis()
		stoppedState.RecoveredBy = "agent"
		stoppedState.ActualDowntimeMs = stoppedState.RecoveredAt - stoppedState.StoppedAt
		if recErr != nil {
			stoppedState.LastError = recErr.Error()
			writeLog("error", "service recovery error: "+recErr.Error())
		} else {
			writeLog("info", fmt.Sprintf("restarted stopped containers in %dms", stoppedState.ActualDowntimeMs))
		}
		if stoppedState.HealthCheckURL != "" {
			if err := hooks.CheckHealthHTTP(context.Background(), stoppedState.HealthCheckURL, 15*time.Second); err != nil {
				stoppedState.HealthOK = false
				writeLog("warn", "health check after restart failed: "+err.Error())
			} else {
				stoppedState.HealthOK = true
				writeLog("info", "health check passed after restart")
			}
		}
		_ = hooks.WriteState(watchdogStatePath, *stoppedState)
	}

	if res == nil {
		msg := "backup failed"
		if runErr != nil {
			msg = engine.Redact(runErr.Error(), []string{password})
		}
		res = &engine.BackupResult{
			Outcome:     "failed",
			Complete:    false,
			ExitCode:    -1,
			RetryClass:  "tool_error",
			SafeMessage: msg,
		}
	}
	writeLog("info", fmt.Sprintf("backup finished: outcome=%s exitCode=%d msg=%s", res.Outcome, res.ExitCode, res.SafeMessage))

	return res
}

// CommitCaptureResult atomically records attempt outcome, batch/replica, and releases holds.
// Deduplicated by (attempt_id, local_seq) so duplicate receipts never create duplicate replicas.
func (r *Runner) CommitCaptureResult(ctx context.Context, jobID, flowID, runID, stepRunID, attemptID, repoID string, localSeq int, res *engine.BackupResult) error {
	resJSON, _ := json.Marshal(res)

	return r.db.WithTx(ctx, func(tx *sql.Tx) error {
		// Stamp the batch after acquiring the single writer, so a concurrent
		// window close cannot overtake a result waiting on the connection.
		now := store.NowMillis()
		// Deduplicate receipt via unique (attempt_id, local_seq) in events table.
		var dup int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE attempt_id=? AND local_seq=?`, attemptID, localSeq).Scan(&dup); err != nil {
			return err
		}
		if dup > 0 {
			return nil
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO events(attempt_id, local_seq, kind, payload_json, created_at, sent_at)
			VALUES(?, ?, 'task.result', ?, ?, ?)
		`, attemptID, localSeq, string(resJSON), now, now); err != nil {
			return err
		}

		attemptState := "failed"
		stepState := "failed"
		runState := "failed"
		jobState := "failed"
		if res.Outcome == "succeeded" && res.Complete {
			attemptState = "succeeded"
			stepState = "succeeded"
			runState = "success"
			jobState = "succeeded"
		} else if res.RetryClass == "cancelled" {
			attemptState = "cancelled"
			stepState = "cancelled"
			runState = "cancelled"
			jobState = "cancelled"
		}

		if res.SnapshotID != "" {
			batchID := store.NewID("bat")
			replicaID := store.NewID("rpl")
			completeInt := 0
			replicaState := "incomplete"
			if res.Complete {
				completeInt = 1
				replicaState = "verified_upload"
			}
			metaBytes, _ := json.Marshal(map[string]any{
				"filesNew":       res.FilesNew,
				"filesChanged":   res.FilesChanged,
				"dataAddedBytes": res.DataAddedBytes,
				"totalBytes":     res.TotalBytes,
				"exitCode":       res.ExitCode,
			})
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO batches(id, flow_id, capture_run, captured_at, complete, provenance)
				VALUES(?,?,?,?,?,'captured')
			`, batchID, flowID, stepRunID, now, completeInt); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO replicas(id, batch_id, repo_id, format, locator, state, meta_json)
				VALUES(?,?,?,'restic',?,?,?)
			`, replicaID, batchID, repoID, res.SnapshotID, replicaState, string(metaBytes)); err != nil {
				return err
			}
			if attemptState == "succeeded" {
				if err := queueCopies(ctx, tx, runID, batchID, replicaID); err != nil {
					return err
				}
			}
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE attempts SET state=?, last_seq=?, result_json=? WHERE id=?
		`, attemptState, localSeq, string(resJSON), attemptID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE step_runs SET state=? WHERE id=?`, stepState, stepRunID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE flow_runs SET state=?, finished_at=? WHERE id=?`, runState, now, runID); err != nil {
			return err
		}
		if err := store.ReleaseRepoHoldsTx(ctx, tx, attemptID); err != nil {
			return err
		}

		if jobID != "" {
			var errJSON sql.NullString
			if jobState != "succeeded" {
				eb, _ := json.Marshal(map[string]any{"code": res.RetryClass, "message": res.SafeMessage})
				errJSON = sql.NullString{String: string(eb), Valid: true}
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE jobs SET state=?, result_json=?, error_json=?, updated_at=? WHERE id=?
			`, jobState, string(resJSON), errJSON, now, jobID); err != nil {
				return err
			}
		}
		return nil
	})
}

// CancelAttempt cancels a currently running attempt and kills its tool process group.
func (r *Runner) CancelAttempt(attemptID string) bool {
	r.mu.Lock()
	cancel, ok := r.cancels[attemptID]
	r.mu.Unlock()
	if ok {
		cancel()
		return true
	}
	return false
}

// StartRestoreJob validates restore target safety (empty dir, allowed root, no repo overlap)
// and launches an async restore job without modifying the source repository.
func (r *Runner) StartRestoreJob(ctx context.Context, actorID string, req RestoreRequest, requestID string) (*store.Job, error) {
	if !r.vault.IsUnlocked() {
		return nil, vault.ErrVaultLocked
	}
	if req.ReplicaID != "" {
		var repoID, locator string
		err := r.db.SQL.QueryRowContext(ctx, `SELECT repo_id, locator FROM replicas WHERE id=? AND format='restic'`, req.ReplicaID).Scan(&repoID, &locator)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, store.ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if (req.RepoID != "" && req.RepoID != repoID) || (req.SnapshotID != "" && req.SnapshotID != locator) {
			return nil, store.ErrNotFound
		}
		req.RepoID = repoID
		req.SnapshotID = locator
	}
	if err := engine.ValidateSnapshotID(req.SnapshotID); err != nil {
		return nil, err
	}
	if req.RepoID == "" || req.TargetDir == "" {
		return nil, errors.New("repoId, snapshotId (or replicaId), and targetDir are required")
	}

	var (
		repoLocator string
		origin      string
		canWrite    int
		secretRef   sql.NullString
		ownerID     string
	)
	err := r.db.SQL.QueryRowContext(ctx, `
		SELECT r.locator, r.origin, r.can_write, r.secret_ref, e.owner_id
		FROM repositories r
		JOIN endpoints e ON e.id = r.endpoint_id
		WHERE r.id=? AND r.detached_at IS NULL
	`, req.RepoID).Scan(&repoLocator, &origin, &canWrite, &secretRef, &ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if ownerID != actorID {
		return nil, errors.New("forbidden")
	}
	if !secretRef.Valid {
		return nil, errors.New("repository missing password credential")
	}

	// Validate target directory is inside AllowedRestores, does not overlap repo, and is empty.
	canonTarget, err := agent.ValidateAllowedPath(req.TargetDir, r.agentCfg.AllowedRestores)
	if err != nil {
		return nil, fmt.Errorf("restore target path denied: %w", err)
	}
	protected := []string{r.agentCfg.StateDir}
	if engine.IsRclone(repoLocator) {
		if err := r.restic.CheckRemote(repoLocator); err != nil {
			return nil, err
		}
	} else {
		protected = append(protected, repoLocator)
	}
	if err := agent.CheckNoOverlap([]string{canonTarget}, protected); err != nil {
		return nil, fmt.Errorf("restore target overlaps protected path: %w", err)
	}
	if err := agent.CheckEmptyDir(canonTarget); err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrConflict, err)
	}

	readOnly := origin == "imported" || canWrite == 0
	jobID := store.NewID("job")
	now := store.NowMillis()
	payload, _ := json.Marshal(req)
	job := &store.Job{
		ID:          jobID,
		Kind:        "restore",
		State:       "running",
		RefID:       &req.RepoID,
		PayloadJSON: payload,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := r.db.WithTx(ctx, func(tx *sql.Tx) error {
		if err := requireRestoreRow(tx.ExecContext(ctx, `
			INSERT INTO jobs(id, kind, state, ref_id, payload_json, created_at, updated_at)
			VALUES(?,?,?,?,?,?,?)
		`, job.ID, job.Kind, job.State, req.RepoID, string(payload), now, now)); err != nil {
			return err
		}
		read := RestoreRead{OwnerID: actorID, RepoID: req.RepoID, ReplicaID: req.ReplicaID, Format: "restic", Locator: req.SnapshotID, TargetDir: canonTarget}
		if read.ReplicaID == "" {
			err := tx.QueryRowContext(ctx, `SELECT id FROM replicas WHERE repo_id=? AND format='restic' AND locator=?`, req.RepoID, req.SnapshotID).Scan(&read.ReplicaID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		return read.register(ctx, tx, job.ID)
	}); err != nil {
		return nil, err
	}
	_ = r.db.RecordAudit(ctx, actorID, "restore.start", req.RepoID+":"+req.SnapshotID, "allow", requestID)

	go func() {
		// Do not mutate job: the HTTP handler may still be encoding it.
		var outcome store.Job
		passBytes, err := r.vault.DecryptCredential(context.Background(), secretRef.String)
		if err != nil {
			outcome.ErrorJSON, _ = json.Marshal(map[string]any{"code": "vault_error", "message": "failed to decrypt repository credential"})
			_ = r.finishRestore(jobID, false, 0, &outcome)
			return
		}
		cacheDir := filepath.Join(r.agentCfg.WorkDir, "cache", req.RepoID)
		res, runErr := r.restic.Restore(context.Background(), engine.RestoreSpec{
			RepoPath:   repoLocator,
			Password:   string(passBytes),
			CacheDir:   cacheDir,
			SnapshotID: req.SnapshotID,
			TargetDir:  canonTarget,
			ReadOnly:   readOnly,
		}, nil)
		outcome.ResultJSON, _ = json.Marshal(res)
		if runErr != nil {
			msg := engine.Redact(runErr.Error(), []string{string(passBytes)})
			outcome.ErrorJSON, _ = json.Marshal(map[string]any{"code": "restore_failed", "message": msg})
		}
		_ = r.finishRestore(jobID, runErr == nil, 0, &outcome)
	}()

	return job, nil
}
