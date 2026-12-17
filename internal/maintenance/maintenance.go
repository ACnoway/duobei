package maintenance

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

var (
	ErrMaintainForbidden = errors.New("repository maintenance permission is disabled (canMaintain=false)")
	ErrPlanExpired       = errors.New("maintenance preview plan has expired; please generate a new preview")
	ErrPlanStale         = errors.New("protection set or repository grant changed since preview; plan invalidated")
	ErrDigestMismatch    = errors.New("maintenance plan digest does not match preview")
)

type PreviewRequest struct {
	RepoID                string   `json:"repoId"`
	TargetBatchIDs        []string `json:"targetBatchIds,omitempty"` // empty = evaluate all eligible batches in repo
	IncludeImported       bool     `json:"includeImported"`          // default false: imported history protected
	RequireVerifiedRemote int      `json:"requireVerifiedRemote"`    // min distinct verified remote physical repos required before evicting
}

type ProtectedItem struct {
	ReplicaID  string `json:"replicaId"`
	BatchID    string `json:"batchId"`
	SnapshotID string `json:"snapshotId"`
	Reason     string `json:"reason"`
}

type ForgetCandidate struct {
	ReplicaID  string `json:"replicaId"`
	BatchID    string `json:"batchId"`
	SnapshotID string `json:"snapshotId"`
}

type PlanPayload struct {
	RepoID                string            `json:"repoId"`
	GrantRev              int               `json:"grantRev"`
	IncludeImported       bool              `json:"includeImported"`
	RequireVerifiedRemote int               `json:"requireVerifiedRemote"`
	WillForget            []ForgetCandidate `json:"willForget"`
	Protected             []ProtectedItem   `json:"protected"`
}

type PreviewResponse struct {
	PlanID    string      `json:"planId"`
	Digest    string      `json:"digest"`
	ExpiresAt int64       `json:"expiresAt"`
	Payload   PlanPayload `json:"payload"`
	AutoClean bool        `json:"autoCleanEnabled"` // always false in v0.1
}

type ExecutionResponse struct {
	PlanID       string               `json:"planId"`
	State        string               `json:"state"`
	ForgetResult *engine.ForgetResult `json:"forgetResult"`
}

// PreviewPlan evaluates snapshot candidates without authorizing any deletions.
func PreviewPlan(ctx context.Context, db *store.DB, actor string, req PreviewRequest) (*PreviewResponse, error) {
	payload, err := computePlanPayload(ctx, db, actor, req)
	if err != nil {
		return nil, err
	}
	digest := computePlanDigest(payload)
	planID := store.NewID("mtn")
	now := store.NowMillis()
	expiresAt := now + int64(15*time.Minute/time.Millisecond)
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	_, err = db.SQL.ExecContext(ctx, `
		INSERT INTO maintenance_plans(id, repo_id, digest, payload_json, expires_at, actor, state, created_at)
		VALUES(?,?,?,?,?,?, 'preview', ?)
	`, planID, req.RepoID, digest, string(raw), expiresAt, actor, now)
	if err != nil {
		return nil, err
	}
	return &PreviewResponse{PlanID: planID, Digest: digest, ExpiresAt: expiresAt, Payload: *payload}, nil
}

// Claim the plan and repository together. A conflict rolls the CAS back, so a
// busy repository does not consume a valid preview. No SQL transaction is held
// while invoking the external tool.
func ExecutePlan(ctx context.Context, db *store.DB, v *vault.Vault, restic *engine.ResticEngine, workDir, planID, expectedDigest, actor string, runPrune bool, allowedRepos []string) (response *ExecutionResponse, err error) {
	if !v.IsUnlocked() {
		return nil, vault.ErrVaultLocked
	}
	var repoID, digest, raw, state string
	var expiresAt int64
	err = db.SQL.QueryRowContext(ctx, `SELECT p.repo_id,p.digest,p.payload_json,p.expires_at,p.state
		FROM maintenance_plans p JOIN repositories r ON r.id=p.repo_id JOIN endpoints e ON e.id=r.endpoint_id
		WHERE p.id=? AND p.actor=? AND e.owner_id=?`, planID, actor, actor).Scan(&repoID, &digest, &raw, &expiresAt, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if state != "preview" {
		return nil, ErrPlanStale
	}
	if store.NowMillis() >= expiresAt {
		if err := oneRow(db.SQL.ExecContext(ctx, `UPDATE maintenance_plans SET state='expired' WHERE id=? AND actor=? AND state='preview' AND expires_at=?`, planID, actor, expiresAt)); err != nil {
			return nil, err
		}
		return nil, ErrPlanExpired
	}
	if digest != expectedDigest {
		return nil, ErrDigestMismatch
	}
	var stored PlanPayload
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return nil, err
	}
	if stored.RepoID != repoID || computePlanDigest(&stored) != digest {
		return nil, ErrPlanStale
	}
	holder := store.NewID("manual")
	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		err := oneRow(tx.ExecContext(ctx, `UPDATE maintenance_plans SET state='executing'
			WHERE id=? AND actor=? AND repo_id=? AND state='preview' AND digest=? AND payload_json=? AND expires_at>?`, planID, actor, repoID, digest, raw, store.NowMillis()))
		if errors.Is(err, store.ErrConflict) {
			return ErrPlanStale
		}
		if err != nil {
			return err
		}
		return store.AcquireMaintenanceTx(ctx, tx, repoID, holder)
	})
	if err != nil {
		return nil, err
	}
	defer release(ctx, db, repoID, holder, &err)
	finalState := "failed"
	defer func() {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if finishErr := oneRow(db.SQL.ExecContext(finish, `UPDATE maintenance_plans SET state=? WHERE id=? AND actor=? AND state='executing'`, finalState, planID, actor)); finishErr != nil {
			err = errors.Join(err, finishErr)
		}
	}()
	var locator string
	var permitted bool
	err = db.SQL.QueryRowContext(ctx, `SELECT r.locator,r.can_maintain FROM repositories r JOIN endpoints e ON e.id=r.endpoint_id
		WHERE r.id=? AND e.owner_id=? AND r.detached_at IS NULL`, repoID, actor).Scan(&locator, &permitted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrMaintainForbidden
	}
	if err != nil {
		return nil, err
	}
	if !permitted {
		return nil, ErrMaintainForbidden
	}
	path, err := maintenancePath(locator, allowedRepos)
	if err != nil {
		return nil, err
	}
	req := PreviewRequest{RepoID: repoID, IncludeImported: stored.IncludeImported, RequireVerifiedRemote: stored.RequireVerifiedRemote}
	for _, x := range stored.WillForget {
		req.TargetBatchIDs = append(req.TargetBatchIDs, x.BatchID)
	}
	for _, x := range stored.Protected {
		req.TargetBatchIDs = append(req.TargetBatchIDs, x.BatchID)
	}
	fresh, err := computePlanPayload(ctx, db, actor, req)
	if err != nil {
		return nil, err
	}
	if computePlanDigest(fresh) != digest {
		finalState = "stale"
		return nil, ErrPlanStale
	}
	if store.NowMillis() >= expiresAt {
		finalState = "expired"
		return nil, ErrPlanExpired
	}
	fg := &engine.ForgetResult{ForgetOK: true, ForgetMessage: "no eligible snapshots to forget"}
	if len(fresh.WillForget) > 0 {
		fg, err = forgetSnapshots(ctx, db, v, restic, actor, workDir, repoID, path, fresh.WillForget, runPrune)
		if err != nil {
			finalState = "partial_failed"
			return &ExecutionResponse{PlanID: planID, State: finalState, ForgetResult: fg}, err
		}
	}
	finalState = "executed"
	return &ExecutionResponse{PlanID: planID, State: finalState, ForgetResult: fg}, nil
}

func computePlanPayload(ctx context.Context, db *store.DB, actor string, req PreviewRequest) (*PlanPayload, error) {
	var grantRev int
	err := db.SQL.QueryRowContext(ctx, `SELECT r.grant_rev FROM repositories r JOIN endpoints e ON e.id=r.endpoint_id WHERE r.id=? AND e.owner_id=? AND r.detached_at IS NULL`, req.RepoID, actor).Scan(&grantRev)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	items, err := evaluate(ctx, db, actor, req, 0, 0, false)
	if err != nil {
		return nil, err
	}
	payload := &PlanPayload{RepoID: req.RepoID, GrantRev: grantRev, IncludeImported: req.IncludeImported, RequireVerifiedRemote: req.RequireVerifiedRemote, WillForget: []ForgetCandidate{}, Protected: []ProtectedItem{}}
	for _, it := range items {
		if it.reason != "" {
			payload.Protected = append(payload.Protected, it.protection())
		} else {
			payload.WillForget = append(payload.WillForget, it.ForgetCandidate)
		}
	}
	sort.Slice(payload.WillForget, func(i, j int) bool { return payload.WillForget[i].SnapshotID < payload.WillForget[j].SnapshotID })
	sort.Slice(payload.Protected, func(i, j int) bool { return payload.Protected[i].SnapshotID < payload.Protected[j].SnapshotID })
	return payload, nil
}

func computePlanDigest(p *PlanPayload) string {
	b, _ := json.Marshal(p)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
