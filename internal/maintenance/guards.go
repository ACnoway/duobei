package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

func oneRow(res sql.Result, err error) error {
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

// Even a canceled HTTP request must finish bookkeeping and release its own lock.
func release(ctx context.Context, db *store.DB, repoID, holder string, result *error) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := store.ReleaseMaintenance(cleanup, db, repoID, holder); err != nil {
		*result = errors.Join(*result, fmt.Errorf("release maintenance hold %s: %w", holder, err))
	}
}

func maintenancePath(path string, allowed []string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", agent.ErrPathNotAllowed
	}
	canonical, err := agent.ValidateAllowedPath(path, allowed)
	if err != nil {
		return "", err
	}
	// Repository creation persisted the canonical path. Never follow a replaced directory.
	if canonical != path {
		return "", agent.ErrPathNotAllowed
	}
	return canonical, nil
}

// ComputeProtectedChainSet includes every ancestor, never a partial traversal on SQL failure.
func ComputeProtectedChainSet(ctx context.Context, db *store.DB, seeds []string) (map[string]bool, error) {
	protected := make(map[string]bool, len(seeds))
	queue := append([]string(nil), seeds...)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if protected[id] {
			continue
		}
		protected[id] = true
		rows, err := db.SQL.QueryContext(ctx, `SELECT predecessor_replica_id FROM chain_members WHERE replica_id=? AND predecessor_replica_id IS NOT NULL`, id)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pred string
			if err := rows.Scan(&pred); err != nil {
				rows.Close()
				return nil, err
			}
			queue = append(queue, pred)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return protected, nil
}

type replica struct {
	ForgetCandidate
	format, reason string
}

// Evaluate all protection predicates in a single SQLite snapshot. The outer
// query also covers incomplete and imported replicas, which still count toward
// keep-latest. Chain directories are not standalone archive_sets: only the
// chain-aware lifecycle may retire those or any of their predecessors.
func evaluate(ctx context.Context, db *store.DB, actor string, req PreviewRequest, keep int, minCheckedAt int64, auto bool) ([]replica, error) {
	if req.RequireVerifiedRemote < 0 || keep < 0 {
		return nil, errors.New("invalid retention settings")
	}
	rows, err := db.SQL.QueryContext(ctx, `
		SELECT r.id,r.batch_id,r.locator,r.format,r.state,b.provenance,
		 EXISTS(SELECT 1 FROM restore_jobs j WHERE j.repo_id=r.repo_id AND j.state NOT IN ('succeeded','failed','canceled','cancelled') AND (j.replica_id IS NULL OR j.replica_id=r.id)),
		 EXISTS(SELECT 1 FROM protections p WHERE p.replica_id=r.id AND p.released_at IS NULL),
		 EXISTS(SELECT 1 FROM deliveries d WHERE d.batch_id=r.batch_id AND d.required=1 AND d.state<>'verified'),
		 EXISTS(SELECT 1 FROM chain_members m WHERE m.replica_id=r.id OR m.predecessor_replica_id=r.id),
		 (SELECT COUNT(DISTINCT dest.physical_key) FROM replicas remote
		  JOIN repositories dest ON dest.id=remote.repo_id AND dest.detached_at IS NULL
		  JOIN endpoints ep ON ep.id=dest.endpoint_id AND ep.owner_id=?
		  JOIN checks c ON c.replica_id=remote.id AND c.passed=1 AND c.checked_at>=?
		  WHERE remote.batch_id=r.batch_id AND dest.physical_key<>src.physical_key AND remote.state='verified'
		  AND (remote.format='restic' OR (c.kind='archive_readback'
		    AND json_extract(c.evidence_json,'$.readbackVersion')=1
		    AND json_extract(c.evidence_json,'$.sigVerified')=1
		    AND length(json_extract(c.evidence_json,'$.manifestSha256'))=64
		    AND json_extract(c.evidence_json,'$.setId')=json_extract(remote.meta_json,'$.setId')))
		  AND NOT EXISTS(SELECT 1 FROM maintenance_holds h WHERE h.repo_id=dest.id)
		  AND NOT EXISTS(SELECT 1 FROM checks newer WHERE newer.replica_id=remote.id AND newer.passed=0 AND newer.checked_at>=c.checked_at))
		FROM replicas r JOIN batches b ON b.id=r.batch_id JOIN repositories src ON src.id=r.repo_id
		WHERE r.repo_id=? AND r.state<>'forgotten' ORDER BY b.captured_at DESC,r.id DESC`, actor, minCheckedAt, req.RepoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	filter := make(map[string]bool, len(req.TargetBatchIDs))
	for _, id := range req.TargetBatchIDs {
		filter[id] = true
	}
	var items []replica
	for rows.Next() {
		var item replica
		var state, provenance string
		var restoring, protected, pending, chain bool
		var verified int
		if err := rows.Scan(&item.ReplicaID, &item.BatchID, &item.SnapshotID, &item.format, &state, &provenance, &restoring, &protected, &pending, &chain, &verified); err != nil {
			return nil, err
		}
		if len(filter) > 0 && !filter[item.BatchID] {
			continue
		}
		switch {
		case len(items) < keep:
			item.reason = "within_keep_latest_count"
		case provenance == "imported" && !req.IncludeImported:
			item.reason = "external_imported_history"
		case restoring:
			item.reason = "active_restore_in_progress"
		case protected:
			item.reason = "active_protection_reference"
		case pending:
			item.reason = "required_downstream_failed_or_pending"
		case chain:
			item.reason = "incremental_chain_dependency"
		case state == "incomplete":
			item.reason = "incomplete_replica"
		case !auto && item.format != "restic":
			item.reason = "not_a_restic_snapshot"
		case verified < req.RequireVerifiedRemote:
			item.reason = fmt.Sprintf("missing_or_expired_remote_verification (%d/%d)", verified, req.RequireVerifiedRemote)
		}
		items = append(items, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return items, nil
}

func (r replica) protection() ProtectedItem {
	return ProtectedItem{ReplicaID: r.ReplicaID, BatchID: r.BatchID, SnapshotID: r.SnapshotID, Reason: r.reason}
}

// The caller owns the durable maintenance hold through both external execution
// and reconciliation of the exact snapshot rows, including prune failures.
func forgetSnapshots(ctx context.Context, db *store.DB, v *vault.Vault, restic *engine.ResticEngine, actor, workDir, repoID, path string, snapshots []ForgetCandidate, prune bool) (*engine.ForgetResult, error) {
	ids := make([]string, 0, len(snapshots))
	for _, item := range snapshots {
		if err := engine.ValidateSnapshotID(item.SnapshotID); err != nil {
			return nil, err
		}
		ids = append(ids, item.SnapshotID)
	}
	var credID string
	err := db.SQL.QueryRowContext(ctx, `SELECT c.id FROM repositories r JOIN credentials c ON c.id=COALESCE(NULLIF(r.maintenance_ref,''),r.secret_ref)
		WHERE r.id=? AND c.owner_id=? AND r.can_maintain=1 AND r.detached_at IS NULL AND r.locator=?`, repoID, actor, path).Scan(&credID)
	if err != nil {
		return nil, err
	}
	password, err := v.DecryptCredential(ctx, credID)
	if err != nil {
		return nil, fmt.Errorf("decrypt maintenance credential: %w", err)
	}
	result, runErr := restic.ForgetAndPrune(ctx, engine.ForgetSpec{RepoPath: path, Password: string(password), CacheDir: filepath.Join(workDir, "cache", "maint-"+repoID), SnapshotIDs: ids, RunPrune: prune})
	if result != nil && result.ForgetOK {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		err := db.WithTx(finish, func(tx *sql.Tx) error {
			for _, item := range snapshots {
				if err := markForgotten(finish, tx, repoID, item, "restic"); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return result, errors.Join(runErr, err)
		}
	}
	return result, runErr
}

func markForgotten(ctx context.Context, tx *sql.Tx, repoID string, item ForgetCandidate, format string) error {
	return oneRow(tx.ExecContext(ctx, `UPDATE replicas SET state='forgotten' WHERE id=? AND batch_id=? AND repo_id=? AND locator=? AND format=? AND state<>'forgotten'`, item.ReplicaID, item.BatchID, repoID, item.SnapshotID, format))
}
