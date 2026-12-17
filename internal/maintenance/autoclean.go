package maintenance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

type AutoCleanPolicy struct {
	ID                    string          `json:"id"`
	OwnerID               string          `json:"ownerId"`
	RepoID                string          `json:"repoId"`
	Name                  string          `json:"name"`
	Enabled               bool            `json:"enabled"`
	IncludeImported       bool            `json:"includeImported"`
	RequireVerifiedRemote int             `json:"requireVerifiedRemote"`
	MaxEvidenceAgeHours   int             `json:"maxEvidenceAgeHours"`
	KeepLatestCount       int             `json:"keepLatestCount"`
	RunPrune              bool            `json:"runPrune"`
	LastRunAt             *int64          `json:"lastRunAt,omitempty"`
	LastResult            json.RawMessage `json:"lastResult,omitempty"`
	CreatedAt             int64           `json:"createdAt"`
}

type AutoCleanResult struct {
	PolicyID     string               `json:"policyId"`
	RepoID       string               `json:"repoId"`
	Blocked      bool                 `json:"blocked"`
	BlockReason  string               `json:"blockReason,omitempty"`
	Forgotten    []ForgetCandidate    `json:"forgotten"`
	Protected    []ProtectedItem      `json:"protected"`
	ForgetResult *engine.ForgetResult `json:"forgetResult,omitempty"`
	ExecutedAt   int64                `json:"executedAt"`
}

// RunAutoCleanup rechecks policy, grants, pause state and all replica guards
// under the same durable repository claim used by manual maintenance.
func RunAutoCleanup(ctx context.Context, db *store.DB, v *vault.Vault, restic *engine.ResticEngine, workDir, policyID string, systemPaused bool, actor, reqID string, allowedRepos []string) (response *AutoCleanResult, err error) {
	res := &AutoCleanResult{PolicyID: policyID, Forgotten: []ForgetCandidate{}, Protected: []ProtectedItem{}, ExecutedAt: store.NowMillis()}
	block := func(reason string) (*AutoCleanResult, error) {
		res.Blocked = true
		res.BlockReason = reason
		if err := db.RecordAudit(ctx, actor, "autoclean.run", policyID, "deny:"+reason, reqID); err != nil {
			return nil, err
		}
		return res, nil
	}
	holder := store.NewID("auto")
	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT p.repo_id FROM cleanup_policies p JOIN repositories r ON r.id=p.repo_id JOIN endpoints e ON e.id=r.endpoint_id
			WHERE p.id=? AND p.owner_id=? AND e.owner_id=?`, policyID, actor, actor).Scan(&res.RepoID)
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return err
		}
		return store.AcquireMaintenanceTx(ctx, tx, res.RepoID, holder)
	})
	if store.IsRepoHoldConflict(err) {
		return block("REPO_BUSY")
	}
	if err != nil {
		return nil, err
	}
	defer release(ctx, db, res.RepoID, holder, &err)
	defer func() {
		if response != nil {
			raw, saveErr := json.Marshal(response)
			if saveErr == nil {
				saveErr = oneRow(db.SQL.ExecContext(context.WithoutCancel(ctx), `UPDATE cleanup_policies SET last_run_at=?,last_result_json=? WHERE id=? AND owner_id=? AND repo_id=?`, res.ExecutedAt, string(raw), policyID, actor, res.RepoID))
			}
			if saveErr != nil {
				err = errors.Join(err, saveErr)
			}
		}
	}()
	var pol AutoCleanPolicy
	var paused, canMaintain, autoEnabled, detached bool
	var locator string
	err = db.SQL.QueryRowContext(ctx, `SELECT p.enabled,p.include_imported,p.require_verified_remote,p.max_evidence_age_hours,p.keep_latest_count,p.run_prune,
		r.locator,r.can_maintain,r.auto_clean_enabled,r.detached_at IS NOT NULL,EXISTS(SELECT 1 FROM system_state WHERE paused=1)
		FROM cleanup_policies p JOIN repositories r ON r.id=p.repo_id JOIN endpoints e ON e.id=r.endpoint_id
		WHERE p.id=? AND p.repo_id=? AND p.owner_id=? AND e.owner_id=?`, policyID, res.RepoID, actor, actor).Scan(
		&pol.Enabled, &pol.IncludeImported, &pol.RequireVerifiedRemote, &pol.MaxEvidenceAgeHours, &pol.KeepLatestCount, &pol.RunPrune,
		&locator, &canMaintain, &autoEnabled, &detached, &paused)
	if err != nil {
		return nil, err
	}
	switch {
	case paused || systemPaused:
		return block("SYSTEM_PAUSED")
	case !v.IsUnlocked():
		return block("VAULT_LOCKED")
	case detached:
		return block("REPO_DETACHED")
	case !canMaintain:
		return block("MAINTAIN_PERMISSION_REVOKED")
	case !autoEnabled:
		return block("REPO_AUTO_CLEAN_DISABLED")
	case !pol.Enabled:
		return block("POLICY_DISABLED")
	case pol.MaxEvidenceAgeHours <= 0 || int64(pol.MaxEvidenceAgeHours) > res.ExecutedAt/3_600_000:
		return block("INVALID_EVIDENCE_AGE")
	}
	path, err := maintenancePath(locator, allowedRepos)
	if err != nil {
		return nil, err
	}
	items, err := evaluate(ctx, db, actor, PreviewRequest{RepoID: res.RepoID, IncludeImported: pol.IncludeImported, RequireVerifiedRemote: pol.RequireVerifiedRemote}, pol.KeepLatestCount, res.ExecutedAt-int64(pol.MaxEvidenceAgeHours)*3_600_000, true)
	if err != nil {
		return nil, err
	}
	// Validate the whole deletion set, including archive metadata and paths,
	// before allowing even the first restic forget.
	var snapshots []ForgetCandidate
	var archives []archiveRemoval
	for _, it := range items {
		switch {
		case it.reason != "":
			res.Protected = append(res.Protected, it.protection())
		case it.format == "restic":
			snapshots = append(snapshots, it.ForgetCandidate)
		default:
			ar, err := prepareArchiveRemoval(ctx, db, res.RepoID, path, it)
			if err != nil {
				return nil, err
			}
			archives = append(archives, ar)
		}
	}
	if len(snapshots) > 0 {
		res.ForgetResult, err = forgetSnapshots(ctx, db, v, restic, actor, workDir, res.RepoID, path, snapshots, pol.RunPrune)
		if res.ForgetResult != nil && res.ForgetResult.ForgetOK {
			res.Forgotten = append(res.Forgotten, snapshots...)
		}
		if err != nil {
			return res, err
		}
	}
	for _, ar := range archives {
		if err := ar.remove(ctx, db); err != nil {
			return res, err
		}
		res.Forgotten = append(res.Forgotten, ar.item.ForgetCandidate)
	}
	return res, db.RecordAudit(ctx, actor, "autoclean.run", fmt.Sprintf("%s:forgot=%d,protected=%d", policyID, len(res.Forgotten), len(res.Protected)), "allow", reqID)
}
