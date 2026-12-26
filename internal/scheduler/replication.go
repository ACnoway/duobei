package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

type ReplicationSpec struct {
	RetryFailedOnly    bool   `json:"retryFailedOnly,omitempty"`
	Mode               string `json:"mode"`
	FlowID             string `json:"flowId"`
	FlowRev            int    `json:"flowRev"`
	StepID             string `json:"stepId"`
	BatchID            string `json:"batchId"`
	SourceRepoID       string `json:"sourceRepoId"`
	TargetRepoID       string `json:"targetRepoId"`
	RunnerNodeID       string `json:"runnerNodeId"`
	VerifyRead         bool   `json:"verifyRead"`
	Format             string `json:"format"`
	AllowPlaintext     bool   `json:"allowPlaintext"`
	AgeRecipientPubKey string `json:"ageRecipientPubKey"`
	RecipientID        string `json:"recipientId"`
	TargetRepoPassword string `json:"targetRepoPassword"`
	MaxPartBytes       int64  `json:"maxPartBytes"`
	SkipReadback       bool   `json:"skipReadback"`
}

type replication struct {
	ReplicationSpec
	owner, holder, run, stepRun                string
	source, target, snapshot                   string
	srcSecret, dstSecret                       string
	capturedAt                                 int64
	automatic, pinned                          bool
	retryCount, retryLimit                     int
	transient                                  bool
	sourceNative, targetNative                 string
	srcGrant, dstGrant, srcVersion, dstVersion int
}

// Resolve and lock exactly the input we will give Restic. No credentials are
// decrypted and no external tools are run inside the transaction.
func (p *replication) claim(ctx context.Context, tx *sql.Tx, r *Runner) error {
	var input, node, fixed string
	if p.FlowID != "" {
		var err error
		fixed, err = p.claimDelivery(ctx, tx)
		if err != nil {
			return err
		}
		p.pinned = fixed != ""
	}

	err := tx.QueryRowContext(ctx, `
		SELECT p.id,p.locator,b.captured_at,src.locator,src.secret_ref,dst.locator,coalesce(dst.secret_ref,''),n.id,coalesce(src.native_id,''),coalesce(dst.native_id,''),
			src.grant_rev,dst.grant_rev,c.version,coalesce(d.version,0)
		FROM batches b JOIN replicas p ON p.batch_id=b.id
		JOIN repositories src ON src.id=p.repo_id AND src.detached_at IS NULL
		JOIN repositories dst ON dst.id=? AND dst.detached_at IS NULL AND dst.can_write=1
		JOIN endpoints a ON a.id=src.endpoint_id AND a.kind='node_local'
		JOIN endpoints z ON z.id=dst.endpoint_id AND z.kind='node_local' AND z.owner_id=a.owner_id AND z.node_id=a.node_id
		JOIN nodes n ON n.id=a.node_id AND n.owner_id=a.owner_id AND n.is_local=1 AND n.revoked_at IS NULL
		JOIN credentials c ON c.id=src.secret_ref AND c.owner_id=a.owner_id AND c.revoked_at IS NULL
		LEFT JOIN credentials d ON d.id=dst.secret_ref AND d.owner_id=a.owner_id AND d.revoked_at IS NULL
		WHERE a.owner_id=? AND b.id=? AND b.complete=1 AND src.id=? AND src.id<>dst.id
		AND p.format='restic' AND p.state IN ('verified_upload','verified','imported_readonly')
		AND (?='' OR n.id=?) AND (?='' OR p.id=?)
		AND ((?='archive' AND dst.secret_ref IS NULL) OR d.id IS NOT NULL)
		AND (b.flow_id IS NULL OR EXISTS (SELECT 1 FROM flows f WHERE f.id=b.flow_id AND f.owner_id=a.owner_id))
		ORDER BY p.id LIMIT 1`, p.TargetRepoID, p.owner, p.BatchID, p.SourceRepoID, p.RunnerNodeID, p.RunnerNodeID, fixed, fixed, p.Mode).
		Scan(&input, &p.snapshot, &p.capturedAt, &p.source, &p.srcSecret, &p.target, &p.dstSecret, &node, &p.sourceNative, &p.targetNative, &p.srcGrant, &p.dstGrant, &p.srcVersion, &p.dstVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	}
	if err != nil {
		return err
	}
	if engine.IsRclone(p.source) {
		return errors.New("网盘不能作为跨仓复制源")
	}
	if engine.IsRclone(p.target) {
		// Never let an ad hoc upload, archive or unpinned flow fall through to local initialization.
		if !p.pinned || p.Mode == "archive" || p.sourceNative == "" || p.targetNative == "" || p.targetNative == p.sourceNative || len(p.snapshot) != 64 {
			return errors.New("仅支持从定时采集固定的硬盘副本在线复制到独立网盘仓库")
		}
		// Withdrawing a root must not consume a pending delivery or retry.
		if r.restic.CheckRemote(p.target) != nil {
			return store.ErrNotFound
		}
	}
	p.RunnerNodeID = node
	if err := engine.ValidateSnapshotID(p.snapshot); err != nil {
		return err
	}
	if p.FlowID == "" {
		// No synthetic flow or attempt for an ad hoc copy. Take both exclusive
		// claims atomically; the same triggers block maintenance and restores.
		p.holder = store.NewID("copy")
		if err := store.AcquireMaintenanceTx(ctx, tx, p.SourceRepoID, p.holder); err != nil {
			return err
		}
		return store.AcquireMaintenanceTx(ctx, tx, p.TargetRepoID, p.holder)
	}

	now := store.NowMillis()
	p.run, p.stepRun, p.holder = store.NewID("run"), store.NewID("sr"), store.NewID("att")
	key := "repl:" + p.StepID + ":" + p.BatchID + ":" + p.run
	if p.automatic {
		key = "on_success:" + p.StepID + ":" + p.BatchID
		if p.retryCount > 0 {
			key += fmt.Sprintf(":retry:%d", p.retryCount)
		}
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO flow_runs(id,flow_id,rev,trigger_key,state,started_at)
		SELECT ?,s.flow_id,s.rev,?,'running',? FROM flow_steps s JOIN flows f ON f.id=s.flow_id
		WHERE f.owner_id=? AND s.flow_id=? AND s.rev=? AND s.step_id=? AND s.op='replicate'
		AND s.source_id=? AND s.target_id=? AND s.runner_id=? RETURNING id`, p.run, key,
		now, p.owner, p.FlowID, p.FlowRev, p.StepID, p.SourceRepoID, p.TargetRepoID, node).Scan(&p.run)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := replicationRow(tx.ExecContext(ctx, `INSERT INTO step_runs(id,run_id,flow_id,rev,step_id,state,available_at)
		VALUES(?,?,?,?,?,'running',?)`, p.stepRun, p.run, p.FlowID, p.FlowRev, p.StepID, now)); err != nil {
		return err
	}
	if err := replicationRow(tx.ExecContext(ctx, `INSERT INTO step_inputs(step_run_id,batch_id,replica_id) VALUES(?,?,?)`, p.stepRun, p.BatchID, input)); err != nil {
		return err
	}
	if err := replicationRow(tx.ExecContext(ctx, `INSERT INTO attempts(id,step_run_id,attempt_no,node_id,epoch,lease_until,last_seq,state)
		VALUES(?,?,1,?,1,?,0,'running')`, p.holder, p.stepRun, node, now+120_000)); err != nil {
		return err
	}
	return r.locks.AcquireOrderedTx(ctx, tx, p.holder, node, map[string]string{p.SourceRepoID: "R", p.TargetRepoID: "W"})
}

func replicationRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("replication record not persisted")
	}
	return nil
}

// Complete in the same transaction as the evidence, or in a separate failure
// transaction after rollback. Never release another operation's locks.
func (p *replication) finish(ctx context.Context, tx *sql.Tx, result *ReplicateResult) error {
	if p.FlowID == "" {
		return replicationHolds(tx.ExecContext(ctx, `DELETE FROM maintenance_holds WHERE holder_id=? AND repo_id IN (?,?)`, p.holder, p.SourceRepoID, p.TargetRepoID))
	}
	state, runState := "failed", "failed"
	if result != nil {
		if err := replicationRow(tx.ExecContext(ctx, `
			INSERT INTO deliveries(flow_id,rev,step_id,target_id,batch_id,state,output_id,required)
			VALUES(?,?,?,?,?,?,?,1) ON CONFLICT(flow_id,step_id,target_id,batch_id)
			DO UPDATE SET state=excluded.state, output_id=excluded.output_id`,
			p.FlowID, p.FlowRev, p.StepID, p.TargetRepoID, p.BatchID, result.State, result.ReplicaID)); err != nil {
			return err
		}
		state, runState = "succeeded", "success"
	}
	var details any
	if p.pinned {
		message := "复制成功，已核对目标快照映射"
		if result == nil {
			message = "复制失败，请检查两端仓库身份、授权及可用空间，修复后按原批次补传"
			var retryAt *int64
			canRetry := p.automatic && p.transient && p.retryCount < p.retryLimit
			if canRetry && engine.IsRclone(p.target) && p.checkCloudGrants(ctx, tx) != nil {
				// A transient tool failure must not silently re-arm a stale grant.
				canRetry = false
			}
			if canRetry {
				// Persist jitter once, in the same commit as failure and lock release.
				delay := (30 * time.Second) << p.retryCount
				at := time.Now().Add(delay + rand.N(delay/4)).UnixMilli()
				retryAt = &at
				message = "复制遇到临时锁冲突或超时，已安排退避重试；请在任务的「失败复制」中核对当前状态"
			}
			if err := replicationRow(tx.ExecContext(ctx, `UPDATE deliveries SET state='failed',retry_at=? WHERE flow_id=? AND rev=? AND step_id=? AND target_id=? AND batch_id=? AND state='transferring'`, retryAt, p.FlowID, p.FlowRev, p.StepID, p.TargetRepoID, p.BatchID)); err != nil {
				return err
			}
		}
		data, _ := json.Marshal(map[string]string{"batchId": p.BatchID, "sourceRepoId": p.SourceRepoID, "targetRepoId": p.TargetRepoID, "safeMessage": message})
		details = string(data)
	}
	if err := replicationRow(tx.ExecContext(ctx, `UPDATE attempts SET state=?,result_json=? WHERE id=? AND state='running'`, state, details, p.holder)); err != nil {
		return err
	}
	if err := replicationRow(tx.ExecContext(ctx, `UPDATE step_runs SET state=? WHERE id=? AND state='running'`, state, p.stepRun)); err != nil {
		return err
	}
	if err := replicationRow(tx.ExecContext(ctx, `UPDATE flow_runs SET state=?,finished_at=? WHERE id=? AND state='running'`, runState, store.NowMillis(), p.run)); err != nil {
		return err
	}
	return replicationHolds(tx.ExecContext(ctx, `DELETE FROM repo_holds WHERE attempt_id=? AND
		((repo_id=? AND mode='R') OR (repo_id=? AND mode='W'))`, p.holder, p.SourceRepoID, p.TargetRepoID))
}

func replicationHolds(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 2 {
		return errors.New("replication hold mismatch")
	}
	return nil
}

func (r *Runner) ReplicateBatch(ctx context.Context, owner string, spec ReplicationSpec) (*ReplicateResult, error) {
	if spec.Mode != "" && spec.Mode != "online" && spec.Mode != "archive" {
		return nil, errors.New("unsupported replication mode")
	}
	bound := spec.FlowID != "" || spec.StepID != "" || spec.FlowRev != 0
	if spec.RetryFailedOnly && (!bound || spec.Mode == "archive") {
		return nil, store.ErrConflict
	}
	if bound && (spec.FlowID == "" || spec.StepID == "" || spec.FlowRev <= 0) {
		return nil, errors.New("flowId, flowRev and stepId must be supplied together")
	}
	if !r.vault.IsUnlocked() {
		return nil, vault.ErrVaultLocked
	}
	p := replication{ReplicationSpec: spec, owner: owner}
	if err := r.db.WithTx(ctx, func(tx *sql.Tx) error { return p.claim(ctx, tx, r) }); err != nil {
		return nil, err
	}
	return p.runClaimed(ctx, r)
}

func (p *replication) runClaimed(ctx context.Context, r *Runner) (*ReplicateResult, error) {
	result, err := p.execute(ctx, r)
	if err == nil {
		return result, nil
	}
	// Never pass through provider diagnostics (including malformed JSON or
	// optional readback errors) to callers of the legacy manual endpoint.
	if engine.IsRclone(p.target) && !errors.Is(err, store.ErrConflict) && !errors.Is(err, vault.ErrVaultLocked) {
		err = errors.New("网盘复制未确认成功，请核对授权及两端仓库状态")
	}
	// Restic has exited. An HTTP client going away must not leak a node slot.
	cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if e := r.db.WithTx(cleanup, func(tx *sql.Tx) error { return p.finish(cleanup, tx, nil) }); e != nil {
		log.Printf("[duobei] replication %s: check retained holds: %v", p.holder, e)
		return nil, errors.Join(err, fmt.Errorf("finalize replication %s: %w", p.holder, e))
	}
	return nil, err
}

func (r *Runner) validateCopyPaths(source, target string) error {
	if engine.IsRclone(source) {
		return agent.ErrPathNotAllowed
	}
	paths := []string{source}
	if engine.IsRclone(target) {
		if err := r.restic.CheckRemote(target); err != nil {
			return err
		}
	} else {
		paths = append(paths, target)
	}
	roots := r.agentCfg.RepositoryRoots()
	for _, path := range paths {
		if canon, err := agent.ValidateAllowedPath(path, roots); err != nil || canon != path {
			return agent.ErrPathNotAllowed
		}
	}
	if agent.CheckNoOverlap(paths[:1], paths[1:]) != nil || agent.CheckNoOverlap(paths, append(r.agentCfg.LocalExclusions(), r.db.Path)) != nil {
		return agent.ErrPathOverlap
	}
	return nil
}

func (p *replication) execute(ctx context.Context, r *Runner) (*ReplicateResult, error) {
	if err := r.validateCopyPaths(p.source, p.target); err != nil {
		return nil, err
	}
	srcPass, err := r.vault.DecryptCredential(ctx, p.srcSecret)
	if err != nil {
		return nil, err
	}
	if p.Mode == "archive" {
		return p.copyArchive(ctx, r, string(srcPass))
	}
	dstPass, err := r.vault.DecryptCredential(ctx, p.dstSecret)
	if err != nil {
		return nil, err
	}
	return p.copyOnline(ctx, r, string(srcPass), string(dstPass))
}
