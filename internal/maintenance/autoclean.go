package maintenance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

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

// ComputeProtectedChainSet recursively traverses chain_members predecessors so retaining any incremental
// version automatically protects its baseline and every intermediate predecessor.
func ComputeProtectedChainSet(ctx context.Context, db *store.DB, seedReplicaIDs []string) map[string]bool {
	protected := make(map[string]bool, len(seedReplicaIDs))
	queue := make([]string, 0, len(seedReplicaIDs))
	for _, id := range seedReplicaIDs {
		if !protected[id] {
			protected[id] = true
			queue = append(queue, id)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		rows, err := db.SQL.QueryContext(ctx, `
			SELECT predecessor_replica_id FROM chain_members WHERE replica_id=? AND predecessor_replica_id IS NOT NULL
		`, cur)
		if err != nil {
			continue
		}
		var preds []string
		for rows.Next() {
			var pred string
			if rows.Scan(&pred) == nil {
				preds = append(preds, pred)
			}
		}
		_ = rows.Close()
		for _, pred := range preds {
			if !protected[pred] {
				protected[pred] = true
				queue = append(queue, pred)
			}
		}
	}
	return protected
}

// RunAutoCleanup enforces ALL P4 safety guardrails before deleting any snapshot or archive batch:
// - System not paused & Vault unlocked
// - Repository can_maintain=1 AND auto_clean_enabled=1 AND policy.enabled=1 (upgrade defaults OFF!)
// - No active restore_jobs, protections, pending/failed required deliveries, or expired check evidence
// - External imported history protected unless explicitly opted in
// - Incremental chain predecessors protected recursively
func RunAutoCleanup(ctx context.Context, db *store.DB, v *vault.Vault, restic *engine.ResticEngine, workDir, policyID string, systemPaused bool, actor, reqID string) (*AutoCleanResult, error) {
	now := store.NowMillis()
	res := &AutoCleanResult{
		PolicyID:   policyID,
		Forgotten:  []ForgetCandidate{},
		Protected:  []ProtectedItem{},
		ExecutedAt: now,
	}

	if systemPaused {
		res.Blocked = true
		res.BlockReason = "SYSTEM_PAUSED"
		_ = db.RecordAudit(ctx, actor, "autoclean.run", policyID, "deny:system_paused", reqID)
		return res, nil
	}
	if !v.IsUnlocked() {
		res.Blocked = true
		res.BlockReason = "VAULT_LOCKED"
		_ = db.RecordAudit(ctx, actor, "autoclean.run", policyID, "deny:vault_locked", reqID)
		return res, nil
	}

	var (
		pol                                  AutoCleanPolicy
		polEn, incImp, runPrune              int
		locator, physKey                     string
		canMaint, autoCleanEn                int
		maintRef, secretRef                  sql.NullString
		detachedAt                           sql.NullInt64
	)
	err := db.SQL.QueryRowContext(ctx, `
		SELECT p.id, p.owner_id, p.repo_id, p.name, p.enabled, p.include_imported,
		       p.require_verified_remote, p.max_evidence_age_hours, p.keep_latest_count, p.run_prune,
		       r.locator, r.physical_key, r.can_maintain, r.auto_clean_enabled, r.maintenance_ref, r.secret_ref, r.detached_at
		FROM cleanup_policies p
		JOIN repositories r ON r.id = p.repo_id
		WHERE p.id = ?
	`, policyID).Scan(
		&pol.ID, &pol.OwnerID, &pol.RepoID, &pol.Name, &polEn, &incImp,
		&pol.RequireVerifiedRemote, &pol.MaxEvidenceAgeHours, &pol.KeepLatestCount, &runPrune,
		&locator, &physKey, &canMaint, &autoCleanEn, &maintRef, &secretRef, &detachedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	pol.Enabled = polEn == 1
	pol.IncludeImported = incImp == 1
	pol.RunPrune = runPrune == 1
	res.RepoID = pol.RepoID

	block := func(reason string) (*AutoCleanResult, error) {
		res.Blocked = true
		res.BlockReason = reason
		saveAutoCleanResult(ctx, db, policyID, now, res)
		_ = db.RecordAudit(ctx, actor, "autoclean.run", policyID, "deny:"+reason, reqID)
		return res, nil
	}

	if detachedAt.Valid {
		return block("REPO_DETACHED")
	}
	if canMaint == 0 {
		return block("MAINTAIN_PERMISSION_REVOKED")
	}
	if autoCleanEn == 0 {
		return block("REPO_AUTO_CLEAN_DISABLED")
	}
	if !pol.Enabled {
		return block("POLICY_DISABLED")
	}

	// Refuse if any active operation holds a lock on this physical repository
	var holds int
	if err := db.SQL.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM repo_holds h JOIN repositories r ON r.id = h.repo_id WHERE r.physical_key=?
	`, physKey).Scan(&holds); err == nil && holds > 0 {
		return block("REPO_BUSY")
	}

	// Load all active replicas in this repo ordered newest -> oldest
	rows, err := db.SQL.QueryContext(ctx, `
		SELECT r.id, r.batch_id, r.format, r.locator, b.provenance
		FROM replicas r
		JOIN batches b ON b.id = r.batch_id
		WHERE r.repo_id=? AND r.state NOT IN ('forgotten')
		ORDER BY b.captured_at DESC, r.id DESC
	`, pol.RepoID)
	if err != nil {
		return nil, err
	}
	type repRow struct {
		rplID, batchID, format, locator, provenance string
	}
	var allReplicas []repRow
	for rows.Next() {
		var rr repRow
		if rows.Scan(&rr.rplID, &rr.batchID, &rr.format, &rr.locator, &rr.provenance) == nil {
			allReplicas = append(allReplicas, rr)
		}
	}
	_ = rows.Close()

	// Pass 1: Identify directly protected replicas and reasons
	directProtected := make(map[string]string)
	minCheckedAt := int64(0)
	if pol.MaxEvidenceAgeHours > 0 {
		minCheckedAt = now - int64(pol.MaxEvidenceAgeHours)*3600*1000
	}

	for idx, it := range allReplicas {
		if pol.KeepLatestCount > 0 && idx < pol.KeepLatestCount {
			directProtected[it.rplID] = "within_keep_latest_count"
			continue
		}
		if it.provenance == "imported" && !pol.IncludeImported {
			directProtected[it.rplID] = "external_imported_history"
			continue
		}
		var activeRestore int
		if err := db.SQL.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM restore_jobs WHERE replica_id=? AND state IN ('queued','running')
		`, it.rplID).Scan(&activeRestore); err == nil && activeRestore > 0 {
			directProtected[it.rplID] = "active_restore_in_progress"
			continue
		}
		var protCount int
		if err := db.SQL.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM protections WHERE replica_id=? AND released_at IS NULL
		`, it.rplID).Scan(&protCount); err == nil && protCount > 0 {
			directProtected[it.rplID] = "active_protection_reference"
			continue
		}
		var pendingDeliv int
		if err := db.SQL.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM deliveries WHERE batch_id=? AND required=1 AND state IN ('waiting_window','pending','transferring','unverified','failed')
		`, it.batchID).Scan(&pendingDeliv); err == nil && pendingDeliv > 0 {
			directProtected[it.rplID] = "required_downstream_failed_or_pending"
			continue
		}
		if pol.RequireVerifiedRemote > 0 {
			var freshVerifiedRemotes int
			if err := db.SQL.QueryRowContext(ctx, `
				SELECT COUNT(DISTINCT rep.physical_key)
				FROM replicas r2
				JOIN repositories rep ON rep.id = r2.repo_id
				JOIN checks c ON c.replica_id = r2.id AND c.passed = 1 AND c.checked_at >= ?
				WHERE r2.batch_id = ? AND rep.physical_key <> ? AND r2.state = 'verified'
			`, minCheckedAt, it.batchID, physKey).Scan(&freshVerifiedRemotes); err == nil && freshVerifiedRemotes < pol.RequireVerifiedRemote {
				directProtected[it.rplID] = fmt.Sprintf("missing_or_expired_remote_verification (%d/%d)", freshVerifiedRemotes, pol.RequireVerifiedRemote)
				continue
			}
		}
	}

	// Pass 2: Expand incremental chain predecessor dependencies
	seed := make([]string, 0, len(directProtected))
	for rid := range directProtected {
		seed = append(seed, rid)
	}
	chainProtected := ComputeProtectedChainSet(ctx, db, seed)

	var resticSnapIDs []string
	var resticRplIDs []string
	var archiveReplicas []repRow

	for _, it := range allReplicas {
		if reason, ok := directProtected[it.rplID]; ok {
			res.Protected = append(res.Protected, ProtectedItem{ReplicaID: it.rplID, BatchID: it.batchID, SnapshotID: it.locator, Reason: reason})
			continue
		}
		if chainProtected[it.rplID] {
			res.Protected = append(res.Protected, ProtectedItem{ReplicaID: it.rplID, BatchID: it.batchID, SnapshotID: it.locator, Reason: "incremental_chain_dependency"})
			continue
		}
		res.Forgotten = append(res.Forgotten, ForgetCandidate{ReplicaID: it.rplID, BatchID: it.batchID, SnapshotID: it.locator})
		if it.format == "restic" {
			resticSnapIDs = append(resticSnapIDs, it.locator)
			resticRplIDs = append(resticRplIDs, it.rplID)
		} else {
			archiveReplicas = append(archiveReplicas, it)
		}
	}

	if len(resticSnapIDs) > 0 {
		credID := ""
		if maintRef.Valid && maintRef.String != "" {
			credID = maintRef.String
		} else if secretRef.Valid {
			credID = secretRef.String
		}
		passBytes, err := v.DecryptCredential(ctx, credID)
		if err != nil {
			return nil, fmt.Errorf("decrypt maintenance credential: %w", err)
		}
		cacheDir := filepath.Join(workDir, "cache", "autoclean-"+pol.RepoID)
		fg, fgErr := restic.ForgetAndPrune(ctx, engine.ForgetSpec{
			RepoPath:    locator,
			Password:    string(passBytes),
			CacheDir:    cacheDir,
			SnapshotIDs: resticSnapIDs,
			RunPrune:    pol.RunPrune,
		})
		res.ForgetResult = fg
		if fg != nil && fg.ForgetOK {
			_ = db.WithTx(ctx, func(tx *sql.Tx) error {
				for _, rid := range resticRplIDs {
					_, _ = tx.ExecContext(ctx, `UPDATE replicas SET state='forgotten' WHERE id=?`, rid)
				}
				return nil
			})
		}
		if fgErr != nil {
			saveAutoCleanResult(ctx, db, policyID, now, res)
			return res, fgErr
		}
	}

	// Recycle eligible complete offline archive sets cleanly by manifest directory
	for _, ar := range archiveReplicas {
		_ = os.RemoveAll(ar.locator)
		_, _ = db.SQL.ExecContext(ctx, `UPDATE replicas SET state='forgotten' WHERE id=?`, ar.rplID)
		_, _ = db.SQL.ExecContext(ctx, `UPDATE archive_sets SET state='forgotten' WHERE manifest_path LIKE ?`, ar.locator+"%")
	}

	saveAutoCleanResult(ctx, db, policyID, now, res)
	_ = db.RecordAudit(ctx, actor, "autoclean.run", fmt.Sprintf("%s:forgot=%d,protected=%d", policyID, len(res.Forgotten), len(res.Protected)), "allow", reqID)
	return res, nil
}

func saveAutoCleanResult(ctx context.Context, db *store.DB, policyID string, now int64, res *AutoCleanResult) {
	raw, _ := json.Marshal(res)
	_, _ = db.SQL.ExecContext(ctx, `UPDATE cleanup_policies SET last_run_at=?, last_result_json=? WHERE id=?`, now, string(raw), policyID)
}
