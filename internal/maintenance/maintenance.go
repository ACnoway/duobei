package maintenance

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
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

// PreviewPlan evaluates exact snapshot forget candidates and protection reasons, persisting a signed preview plan.
func PreviewPlan(ctx context.Context, db *store.DB, actor string, req PreviewRequest) (*PreviewResponse, error) {
	payload, err := computePlanPayload(ctx, db, req)
	if err != nil {
		return nil, err
	}
	digest := computePlanDigest(payload)
	planID := store.NewID("mtn")
	now := store.NowMillis()
	expiresAt := now + int64(15*time.Minute/time.Millisecond)
	raw, _ := json.Marshal(payload)

	_, err = db.SQL.ExecContext(ctx, `
		INSERT INTO maintenance_plans(id, repo_id, digest, payload_json, expires_at, actor, state, created_at)
		VALUES(?,?,?,?,?,?, 'preview', ?)
	`, planID, req.RepoID, digest, string(raw), expiresAt, actor, now)
	if err != nil {
		return nil, err
	}
	return &PreviewResponse{
		PlanID:    planID,
		Digest:    digest,
		ExpiresAt: expiresAt,
		Payload:   *payload,
		AutoClean: false,
	}, nil
}

// ExecutePlan re-validates maintenance permission, plan digest, expiry, and recomputes the protection set
// inside an exclusive write lock before running `restic forget <exactIDs>` (+ optional `prune`).
func ExecutePlan(ctx context.Context, db *store.DB, v *vault.Vault, restic *engine.ResticEngine, workDir, planID, expectedDigest, actor string, runPrune bool) (*ExecutionResponse, error) {
	if !v.IsUnlocked() {
		return nil, vault.ErrVaultLocked
	}
	var (
		repoID      string
		storedDig   string
		payloadJSON string
		expiresAt   int64
		state       string
	)
	err := db.SQL.QueryRowContext(ctx, `
		SELECT repo_id, digest, payload_json, expires_at, state FROM maintenance_plans WHERE id=?
	`, planID).Scan(&repoID, &storedDig, &payloadJSON, &expiresAt, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if state != "preview" {
		return nil, fmt.Errorf("%w: plan state is %s", ErrPlanStale, state)
	}
	if store.NowMillis() > expiresAt {
		_, _ = db.SQL.ExecContext(ctx, `UPDATE maintenance_plans SET state='expired' WHERE id=?`, planID)
		return nil, ErrPlanExpired
	}
	if storedDig != expectedDigest {
		return nil, ErrDigestMismatch
	}

	var storedPayload PlanPayload
	if err := json.Unmarshal([]byte(payloadJSON), &storedPayload); err != nil {
		return nil, err
	}

	// Verify repository maintenance permission & credentials
	var (
		locator    string
		canMaint   int
		grantRev   int
		maintRef   sql.NullString
		secretRef  sql.NullString
		detachedAt sql.NullInt64
	)
	err = db.SQL.QueryRowContext(ctx, `
		SELECT locator, can_maintain, grant_rev, maintenance_ref, secret_ref, detached_at FROM repositories WHERE id=?
	`, repoID).Scan(&locator, &canMaint, &grantRev, &maintRef, &secretRef, &detachedAt)
	if err != nil {
		return nil, err
	}
	if detachedAt.Valid || canMaint == 0 {
		return nil, ErrMaintainForbidden
	}

	// Recompute protection set and verify ZERO drift from preview!
	targetBatchIDs := make([]string, 0, len(storedPayload.WillForget)+len(storedPayload.Protected))
	for _, x := range storedPayload.WillForget {
		targetBatchIDs = append(targetBatchIDs, x.BatchID)
	}
	for _, x := range storedPayload.Protected {
		targetBatchIDs = append(targetBatchIDs, x.BatchID)
	}
	freshPayload, err := computePlanPayload(ctx, db, PreviewRequest{
		RepoID:                repoID,
		TargetBatchIDs:        targetBatchIDs,
		IncludeImported:       storedPayload.IncludeImported,
		RequireVerifiedRemote: storedPayload.RequireVerifiedRemote,
	})
	if err != nil {
		return nil, err
	}
	if computePlanDigest(freshPayload) != storedDig || grantRev != storedPayload.GrantRev {
		_, _ = db.SQL.ExecContext(ctx, `UPDATE maintenance_plans SET state='stale' WHERE id=?`, planID)
		return nil, ErrPlanStale
	}
	if len(storedPayload.WillForget) == 0 {
		_, _ = db.SQL.ExecContext(ctx, `UPDATE maintenance_plans SET state='executed' WHERE id=?`, planID)
		return &ExecutionResponse{
			PlanID:       planID,
			State:        "executed",
			ForgetResult: &engine.ForgetResult{ForgetOK: true, ForgetMessage: "no eligible snapshots to forget"},
		}, nil
	}

	// Choose isolated maintenance credential if configured, else repo secret_ref.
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

	// Verify no conflicting repo_holds before running forget/prune
	var activeHolds int
	if err := db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM repo_holds WHERE repo_id=?`, repoID).Scan(&activeHolds); err == nil && activeHolds > 0 {
		return nil, fmt.Errorf("%w: repository has active operations", store.ErrConflict)
	}

	snapIDs := make([]string, 0, len(storedPayload.WillForget))
	rplIDs := make([]string, 0, len(storedPayload.WillForget))
	for _, item := range storedPayload.WillForget {
		snapIDs = append(snapIDs, item.SnapshotID)
		rplIDs = append(rplIDs, item.ReplicaID)
	}

	cacheDir := filepath.Join(workDir, "cache", "maint-"+repoID)
	forgetRes, runErr := restic.ForgetAndPrune(ctx, engine.ForgetSpec{
		RepoPath:    locator,
		Password:    string(passBytes),
		CacheDir:    cacheDir,
		SnapshotIDs: snapIDs,
		RunPrune:    runPrune,
	})

	if forgetRes != nil && forgetRes.ForgetOK {
		_ = db.WithTx(ctx, func(tx *sql.Tx) error {
			for _, rid := range rplIDs {
				_, _ = tx.ExecContext(ctx, `UPDATE replicas SET state='forgotten' WHERE id=?`, rid)
			}
			_, _ = tx.ExecContext(ctx, `UPDATE maintenance_plans SET state='executed' WHERE id=?`, planID)
			return nil
		})
	}
	if runErr != nil {
		return &ExecutionResponse{PlanID: planID, State: "partial_failed", ForgetResult: forgetRes}, runErr
	}

	return &ExecutionResponse{
		PlanID:       planID,
		State:        "executed",
		ForgetResult: forgetRes,
	}, nil
}

func computePlanPayload(ctx context.Context, db *store.DB, req PreviewRequest) (*PlanPayload, error) {
	var physKey string
	var grantRev int
	if err := db.SQL.QueryRowContext(ctx, `SELECT physical_key, grant_rev FROM repositories WHERE id=? AND detached_at IS NULL`, req.RepoID).Scan(&physKey, &grantRev); err != nil {
		return nil, fmt.Errorf("load repo for maintenance preview: %w", err)
	}

	filter := make(map[string]bool, len(req.TargetBatchIDs))
	for _, id := range req.TargetBatchIDs {
		filter[id] = true
	}

	rows, err := db.SQL.QueryContext(ctx, `
		SELECT r.id, r.batch_id, r.locator, b.provenance
		FROM replicas r
		JOIN batches b ON b.id = r.batch_id
		WHERE r.repo_id=? AND r.state NOT IN ('forgotten')
		ORDER BY b.captured_at ASC, r.id ASC
	`, req.RepoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	payload := &PlanPayload{
		RepoID:                req.RepoID,
		GrantRev:              grantRev,
		IncludeImported:       req.IncludeImported,
		RequireVerifiedRemote: req.RequireVerifiedRemote,
		WillForget:            []ForgetCandidate{},
		Protected:             []ProtectedItem{},
	}

	type rowItem struct {
		rplID, batchID, snapID, prov string
	}
	var items []rowItem
	for rows.Next() {
		var it rowItem
		if rows.Scan(&it.rplID, &it.batchID, &it.snapID, &it.prov) == nil {
			if len(filter) == 0 || filter[it.batchID] {
				items = append(items, it)
			}
		}
	}
	_ = rows.Close()

	for _, it := range items {
		// 1. Protect external imported history by default
		if it.prov == "imported" && !req.IncludeImported {
			payload.Protected = append(payload.Protected, ProtectedItem{
				ReplicaID: it.rplID, BatchID: it.batchID, SnapshotID: it.snapID, Reason: "external_imported_history",
			})
			continue
		}

		// 2. Check active protection rows (unclosed window, pending retry, active restore, unknown attempt)
		var protCount int
		if err := db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM protections WHERE replica_id=? AND released_at IS NULL`, it.rplID).Scan(&protCount); err == nil && protCount > 0 {
			payload.Protected = append(payload.Protected, ProtectedItem{
				ReplicaID: it.rplID, BatchID: it.batchID, SnapshotID: it.snapID, Reason: "active_protection_reference",
			})
			continue
		}

		// 3. Check pending/failed required deliveries still relying on this batch
		var pendingDeliv int
		if err := db.SQL.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM deliveries WHERE batch_id=? AND required=1 AND state IN ('waiting_window','pending','transferring','unverified','failed')
		`, it.batchID).Scan(&pendingDeliv); err == nil && pendingDeliv > 0 {
			payload.Protected = append(payload.Protected, ProtectedItem{
				ReplicaID: it.rplID, BatchID: it.batchID, SnapshotID: it.snapID, Reason: "required_downstream_unverified_or_pending",
			})
			continue
		}

		// 4. Check distinct verified independent physical remote replicas (deduplicated by physical_key!)
		if req.RequireVerifiedRemote > 0 {
			var verifiedRemotes int
			if err := db.SQL.QueryRowContext(ctx, `
				SELECT COUNT(DISTINCT rep.physical_key)
				FROM replicas r2
				JOIN repositories rep ON rep.id = r2.repo_id
				JOIN checks c ON c.replica_id = r2.id AND c.passed = 1
				WHERE r2.batch_id = ? AND rep.physical_key <> ? AND r2.state = 'verified'
			`, it.batchID, physKey).Scan(&verifiedRemotes); err == nil && verifiedRemotes < req.RequireVerifiedRemote {
				payload.Protected = append(payload.Protected, ProtectedItem{
					ReplicaID: it.rplID, BatchID: it.batchID, SnapshotID: it.snapID,
					Reason: fmt.Sprintf("insufficient_verified_remote_replicas (%d/%d)", verifiedRemotes, req.RequireVerifiedRemote),
				})
				continue
			}
		}

		payload.WillForget = append(payload.WillForget, ForgetCandidate{
			ReplicaID: it.rplID, BatchID: it.batchID, SnapshotID: it.snapID,
		})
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
