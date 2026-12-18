package scheduler

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/archive"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

type ModePolicy struct {
	Mode               string `json:"mode"`               // online, auto, archive
	ArchiveFormat      string `json:"archiveFormat"`      // tar_zst, tar_zst_age, restic_tar
	AllowFallback      bool   `json:"allowFallback"`      // permit degrading online -> archive
	AllowPlaintext     bool   `json:"allowPlaintext"`     // explicit plaintext opt-in
	Encrypted          bool   `json:"encrypted"`          // branch is encrypted; NEVER auto-degrade to plaintext
	TrafficBudgetBytes int64  `json:"trafficBudgetBytes"` // 0 = unlimited
	TempBudgetBytes    int64  `json:"tempBudgetBytes"`    // 0 = unlimited
}

type FallbackDecision struct {
	Action          string `json:"action"`          // proceed_online, fallback_archive, backoff_retry, reauth_required, paused_over_budget, fail
	EffectiveMode   string `json:"effectiveMode"`   // online, archive
	EffectiveFormat string `json:"effectiveFormat"` // restic, tar_zst_age, restic_tar, tar_zst
	Reason          string `json:"reason"`
}

// DecideTransferMode enforces v0.1 downgrade rules:
// - Auth failure -> reauth_required (never degrades)
// - Transient rate limit/timeout -> backoff_retry (never degrades)
// - Persistent repo/lock failure -> degrade to isolated archive prefix ONLY if permitted & within budget
// - Encrypted branches NEVER automatically switch to plaintext tar_zst
func DecideTransferMode(policy ModePolicy, lastErrClass string, estimatedBytes, availableTempBytes int64) FallbackDecision {
	if policy.Mode == "archive" {
		format := policy.ArchiveFormat
		if format == "" {
			format = archive.FormatTarZstAge
		}
		if format == archive.FormatTarZst && (!policy.AllowPlaintext || policy.Encrypted) {
			return FallbackDecision{Action: "fail", Reason: "encrypted branch refuses plaintext tar_zst"}
		}
		if overBudget(policy, estimatedBytes, availableTempBytes) {
			return FallbackDecision{Action: "paused_over_budget", EffectiveMode: "archive", Reason: "estimated archive size exceeds traffic or temp space budget"}
		}
		return FallbackDecision{Action: "fallback_archive", EffectiveMode: "archive", EffectiveFormat: format, Reason: "explicit archive mode"}
	}

	switch lastErrClass {
	case "":
		return FallbackDecision{Action: "proceed_online", EffectiveMode: "online", EffectiveFormat: "restic", Reason: "online repo active"}
	case "wrong_password", "auth_expired", "token_expired":
		return FallbackDecision{Action: "reauth_required", EffectiveMode: "online", Reason: "credential or OAuth token requires re-authorization"}
	case "rate_limited", "timeout", "transient_network":
		return FallbackDecision{Action: "backoff_retry", EffectiveMode: "online", Reason: "transient error; apply exponential backoff"}
	case "repo_locked_unsupported", "lock_failed", "repo_incompatible":
		if policy.Mode != "auto" && !policy.AllowFallback {
			return FallbackDecision{Action: "fail", EffectiveMode: "online", Reason: "branch does not allow automatic fallback to archive"}
		}
		if overBudget(policy, estimatedBytes, availableTempBytes) {
			return FallbackDecision{Action: "paused_over_budget", EffectiveMode: "online", Reason: "fallback archive exceeds configured traffic or temp space budget"}
		}
		// Auto-fallback from online Restic repo defaults to restic_tar; NEVER plaintext!
		fmtChoice := policy.ArchiveFormat
		if fmtChoice == "" || fmtChoice == archive.FormatTarZst {
			fmtChoice = archive.FormatResticTar
		}
		return FallbackDecision{
			Action:          "fallback_archive",
			EffectiveMode:   "archive",
			EffectiveFormat: fmtChoice,
			Reason:          "persistent lock/repo incompatibility; switching to isolated archive prefix",
		}
	default:
		return FallbackDecision{Action: "fail", EffectiveMode: "online", Reason: "unrecoverable error: " + lastErrClass}
	}
}

func overBudget(p ModePolicy, estimated, availTemp int64) bool {
	if estimated <= 0 {
		return false
	}
	if p.TrafficBudgetBytes > 0 && estimated > p.TrafficBudgetBytes {
		return true
	}
	if p.TempBudgetBytes > 0 && estimated > p.TempBudgetBytes {
		return true
	}
	if availTemp > 0 && estimated > availTemp {
		return true
	}
	return false
}

type ReplicateOnlineSpec struct {
	FlowID       string
	FlowRev      int
	StepID       string
	BatchID      string
	SourceRepoID string
	TargetRepoID string
	RunnerNodeID string
	WorkDir      string
	VerifyRead   bool
}

type ReplicateResult struct {
	BatchID          string `json:"batchId"`
	TargetRepoID     string `json:"targetRepoId"`
	ReplicaID        string `json:"replicaId"`
	Mode             string `json:"mode"` // online, archive
	Format           string `json:"format"`
	TargetSnapshotID string `json:"targetSnapshotId,omitempty"`
	ArchiveSetID     string `json:"archiveSetId,omitempty"`
	State            string `json:"state"` // verified, unverified
}

// ReplicateBatchOnline copies an exact source batch snapshot from SourceRepoID to TargetRepoID,
// acquiring R on source and W on target, and persisting replica + delivery + verification evidence.
func ReplicateBatchOnline(ctx context.Context, db *store.DB, v *vault.Vault, restic *engine.ResticEngine, lm *LockManager, spec ReplicateOnlineSpec) (*ReplicateResult, error) {
	if !v.IsUnlocked() {
		return nil, vault.ErrVaultLocked
	}
	var srcSnapID, srcLocator, srcSecretRef string
	err := db.SQL.QueryRowContext(ctx, `
		SELECT rpl.locator, rep.locator, rep.secret_ref
		FROM replicas rpl
		JOIN repositories rep ON rep.id = rpl.repo_id
		WHERE rpl.batch_id=? AND rpl.repo_id=? AND rpl.state <> 'incomplete' LIMIT 1
	`, spec.BatchID, spec.SourceRepoID).Scan(&srcSnapID, &srcLocator, &srcSecretRef)
	if err != nil {
		return nil, fmt.Errorf("resolve source replica for batch %s: %w", spec.BatchID, err)
	}

	var dstLocator, dstSecretRef string
	var dstCanWrite int
	var dstDetached sql.NullInt64
	err = db.SQL.QueryRowContext(ctx, `
		SELECT locator, secret_ref, can_write, detached_at FROM repositories WHERE id=?
	`, spec.TargetRepoID).Scan(&dstLocator, &dstSecretRef, &dstCanWrite, &dstDetached)
	if err != nil {
		return nil, fmt.Errorf("load target repo %s: %w", spec.TargetRepoID, err)
	}
	if dstDetached.Valid || dstCanWrite == 0 {
		return nil, errors.New("forbidden: target repository is detached or read-only")
	}

	srcPass, err := v.DecryptCredential(ctx, srcSecretRef)
	if err != nil {
		return nil, err
	}
	dstPass, err := v.DecryptCredential(ctx, dstSecretRef)
	if err != nil {
		return nil, err
	}

	// Create lightweight attempt & acquire R on source + W on target
	now := store.NowMillis()
	attemptID := store.NewID("att")
	runID := store.NewID("run")
	stepRunID := store.NewID("sr")
	if spec.FlowID != "" && spec.StepID != "" {
		err = db.WithTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO flow_runs(id,flow_id,rev,trigger_key,state,started_at) VALUES(?,?,?,?, 'running', ?)`,
				runID, spec.FlowID, spec.FlowRev, "repl:"+spec.StepID+":"+spec.BatchID+":"+store.NewID("t"), now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO step_runs(id,run_id,flow_id,rev,step_id,state,available_at) VALUES(?,?,?,?,?,'running',?)`,
				stepRunID, runID, spec.FlowID, spec.FlowRev, spec.StepID, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO attempts(id,step_run_id,attempt_no,node_id,epoch,lease_until,last_seq,state) VALUES(?,?,1,?,1,?,0,'running')`,
				attemptID, stepRunID, spec.RunnerNodeID, now+120_000); err != nil {
				return err
			}
			return lm.AcquireOrderedTx(ctx, tx, attemptID, spec.RunnerNodeID, map[string]string{
				spec.SourceRepoID: "R",
				spec.TargetRepoID: "W",
			})
		})
		if err != nil {
			return nil, err
		}
		defer func() {
			_ = db.WithTx(context.Background(), func(tx *sql.Tx) error {
				return store.ReleaseRepoHoldsTx(context.Background(), tx, attemptID)
			})
		}()
	}

	cacheDir := filepath.Join(spec.WorkDir, "cache", "copy-"+spec.TargetRepoID)
	cpRes, err := restic.CopySnapshot(ctx, engine.CopySpec{
		SrcRepoPath:       srcLocator,
		SrcPassword:       string(srcPass),
		DstRepoPath:       dstLocator,
		DstPassword:       string(dstPass),
		CacheDir:          cacheDir,
		SourceSnapshotID:  srcSnapID,
		InitTargetIfEmpty: true,
	})
	if err != nil {
		if spec.FlowID != "" {
			_, _ = db.SQL.ExecContext(ctx, `UPDATE attempts SET state='failed' WHERE id=?; UPDATE step_runs SET state='failed' WHERE id=?; UPDATE flow_runs SET state='failed', finished_at=? WHERE id=?`,
				attemptID, stepRunID, store.NowMillis(), runID)
		}
		return nil, err
	}

	checkKind := "restic_copy_verify"
	if spec.VerifyRead {
		if _, err := restic.CheckRepo(ctx, dstLocator, string(dstPass), cacheDir, true); err != nil {
			return nil, fmt.Errorf("post-copy readback check failed: %w", err)
		}
		checkKind = "restic_check_read_data"
	}

	replicaID := store.NewID("rpl")
	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		// Check if replica already exists for this target snapshot
		var existingID string
		if e := tx.QueryRowContext(ctx, `SELECT id FROM replicas WHERE repo_id=? AND locator=?`, spec.TargetRepoID, cpRes.TargetSnapshotID).Scan(&existingID); e == nil {
			replicaID = existingID
		} else {
			meta, _ := json.Marshal(map[string]any{"sourceSnapshotId": srcSnapID, "mode": "online"})
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO replicas(id, batch_id, repo_id, format, locator, state, meta_json)
				VALUES(?,?,?,'restic',?,'verified',?)
			`, replicaID, spec.BatchID, spec.TargetRepoID, cpRes.TargetSnapshotID, string(meta)); err != nil {
				return err
			}
		}
		evid, _ := json.Marshal(map[string]any{"sourceSnapshotId": srcSnapID, "targetSnapshotId": cpRes.TargetSnapshotID})
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO checks(id, replica_id, kind, passed, checked_at, evidence_json)
			VALUES(?,?,?,1,?,?)
		`, store.NewID("chk"), replicaID, checkKind, store.NowMillis(), string(evid)); err != nil {
			return err
		}
		if spec.FlowID != "" && spec.StepID != "" {
			_, _ = tx.ExecContext(ctx, `
				INSERT INTO deliveries(flow_id, rev, step_id, target_id, batch_id, state, output_id, required)
				VALUES(?,?,?,?,?,'verified',?,1)
				ON CONFLICT(flow_id, step_id, target_id, batch_id) DO UPDATE SET state='verified', output_id=excluded.output_id
			`, spec.FlowID, spec.FlowRev, spec.StepID, spec.TargetRepoID, spec.BatchID, replicaID)
			_, _ = tx.ExecContext(ctx, `UPDATE attempts SET state='succeeded' WHERE id=?`, attemptID)
			_, _ = tx.ExecContext(ctx, `UPDATE step_runs SET state='succeeded' WHERE id=?`, stepRunID)
			_, _ = tx.ExecContext(ctx, `UPDATE flow_runs SET state='success', finished_at=? WHERE id=?`, store.NowMillis(), runID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &ReplicateResult{
		BatchID:          spec.BatchID,
		TargetRepoID:     spec.TargetRepoID,
		ReplicaID:        replicaID,
		Mode:             "online",
		Format:           "restic",
		TargetSnapshotID: cpRes.TargetSnapshotID,
		State:            "verified",
	}, nil
}

type ReplicateArchiveSpec struct {
	OwnerID            string
	FlowID             string
	FlowRev            int
	StepID             string
	BatchID            string
	SourceRepoID       string
	TargetRepoID       string
	Format             string // tar_zst, tar_zst_age, restic_tar
	AllowPlaintext     bool
	AgeRecipientPubKey string
	RecipientID        string
	TargetRepoPassword string
	MaxPartBytes       int64
	WorkDir            string
	SkipReadback       bool // write only; never publish verification evidence
}

// ReplicateBatchArchive exports a pinned source batch into a signed multi-part offline archive set
// stored under an isolated prefix inside TargetRepoID's locator.
func ReplicateBatchArchive(ctx context.Context, db *store.DB, v *vault.Vault, restic *engine.ResticEngine, spec ReplicateArchiveSpec) (*ReplicateResult, error) {
	if !v.IsUnlocked() {
		return nil, vault.ErrVaultLocked
	}
	if spec.BatchID == "." || !filepath.IsLocal(spec.BatchID) || filepath.Base(spec.BatchID) != spec.BatchID {
		return nil, archive.ErrUnsafeArchivePath
	}
	var srcSnapID, srcLocator, srcSecretRef string
	var capturedAtMs int64
	err := db.SQL.QueryRowContext(ctx, `
		SELECT rpl.locator, rep.locator, rep.secret_ref, b.captured_at
		FROM replicas rpl
		JOIN repositories rep ON rep.id = rpl.repo_id
		JOIN endpoints e ON e.id=rep.endpoint_id AND e.owner_id=?
		JOIN batches b ON b.id = rpl.batch_id
		WHERE rpl.batch_id=? AND rpl.repo_id=? AND rep.detached_at IS NULL
		AND rpl.format='restic' AND rpl.state NOT IN ('incomplete','forgotten') LIMIT 1
	`, spec.OwnerID, spec.BatchID, spec.SourceRepoID).Scan(&srcSnapID, &srcLocator, &srcSecretRef, &capturedAtMs)
	if err != nil {
		return nil, fmt.Errorf("resolve source snapshot for archive: %w", err)
	}

	var dstLocator string
	var dstCanWrite int
	err = db.SQL.QueryRowContext(ctx, `SELECT r.locator, r.can_write FROM repositories r
		JOIN endpoints e ON e.id=r.endpoint_id WHERE r.id=? AND r.detached_at IS NULL AND e.owner_id=?`,
		spec.TargetRepoID, spec.OwnerID).Scan(&dstLocator, &dstCanWrite)
	if err != nil {
		return nil, fmt.Errorf("load archive target repo: %w", err)
	}
	if dstCanWrite == 0 {
		return nil, errors.New("forbidden: archive destination repository is read-only")
	}

	srcPass, err := v.DecryptCredential(ctx, srcSecretRef)
	if err != nil {
		return nil, err
	}
	signerID, privKey, err := EnsureSigningKey(ctx, db, v, spec.OwnerID)
	if err != nil {
		return nil, err
	}

	setID := store.NewID("set")
	setDir := filepath.Join(dstLocator, "archives", spec.BatchID, setID)
	if resolved, err := agent.CanonicalPath(setDir); err != nil || resolved != setDir {
		return nil, archive.ErrUnsafeArchivePath
	}
	build := archive.BuildSpec{
		SetID:              setID,
		BatchID:            spec.BatchID,
		CapturedAt:         time.UnixMilli(capturedAtMs).UTC(),
		Format:             spec.Format,
		AllowPlaintext:     spec.AllowPlaintext,
		SrcRepoPath:        srcLocator,
		SrcRepoPassword:    string(srcPass),
		SourceSnapshotID:   srcSnapID,
		OutputSetDir:       setDir,
		WorkDir:            spec.WorkDir,
		MaxPartBytes:       spec.MaxPartBytes,
		AgeRecipientPubKey: spec.AgeRecipientPubKey,
		RecipientID:        spec.RecipientID,
		TargetRepoPassword: spec.TargetRepoPassword,
		SignerID:           signerID,
		SigningPrivKey:     privKey,
	}
	buildRes, err := archive.BuildSignedArchiveSet(ctx, restic, build)
	if err != nil {
		return nil, err
	}
	return recordArchiveReplica(ctx, db, spec, build, buildRes)
}

// Verify final storage before starting the transaction. A failed readback or
// evidence write must not publish the set, replica or delivery as verified.
func recordArchiveReplica(ctx context.Context, db *store.DB, spec ReplicateArchiveSpec, build archive.BuildSpec, buildRes *archive.BuildResult) (*ReplicateResult, error) {
	setID, setDir, srcSnapID, signerID := build.SetID, build.OutputSetDir, build.SourceSnapshotID, build.SignerID
	m := buildRes.Manifest
	if m.SetID != setID || m.BatchID != spec.BatchID || m.SourceSnapshotID != srcSnapID || m.Format != spec.Format ||
		m.CapturedAt != build.CapturedAt.UTC().Format(time.RFC3339) || m.SignerID != signerID || m.RecipientID != spec.RecipientID {
		return nil, errors.New("archive identity does not match replication request")
	}
	var pubB64 string
	if err := db.SQL.QueryRowContext(ctx, `SELECT public_key_b64 FROM signing_keys WHERE id=? AND owner_id=?`, signerID, spec.OwnerID).Scan(&pubB64); err != nil {
		return nil, fmt.Errorf("resolve trusted archive signer: %w", err)
	}
	state := "unverified"
	var evidence []byte
	var verifiedAt sql.NullInt64
	if !spec.SkipReadback {
		key, err := base64.StdEncoding.DecodeString(pubB64)
		if err != nil {
			return nil, archive.ErrSignatureInvalid
		}
		readback, err := archive.VerifyArchiveReadback(ctx, setDir, key, buildRes)
		if err != nil {
			return nil, fmt.Errorf("archive readback failed: %w", err)
		}
		evidence, err = json.Marshal(readback)
		if err != nil {
			return nil, err
		}
		state = "verified"
		verifiedAt = sql.NullInt64{Int64: store.NowMillis(), Valid: true}
	}
	now := store.NowMillis()

	replicaID := store.NewID("rpl")
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		// Recheck the owner, destination and pinned signer after a long read.
		var locator string
		if err := tx.QueryRowContext(ctx, `SELECT r.locator FROM repositories r JOIN endpoints e ON e.id=r.endpoint_id
			JOIN signing_keys sk ON sk.owner_id=e.owner_id AND sk.id=? AND sk.public_key_b64=?
			WHERE r.id=? AND e.owner_id=? AND r.can_write=1 AND r.detached_at IS NULL`,
			signerID, pubB64, spec.TargetRepoID, spec.OwnerID).Scan(&locator); err != nil {
			return err
		}
		if setDir != filepath.Join(locator, "archives", spec.BatchID, setID) {
			return archive.ErrUnsafeArchivePath
		}
		insert := func(query string, args ...any) error {
			res, err := tx.ExecContext(ctx, query, args...)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return errors.New("archive record not persisted")
			}
			return nil
		}
		if err := insert(`
			INSERT INTO archive_sets(id, batch_id, repo_id, format, source_snapshot_id, target_snapshot_id, signer_id, recipient_id, manifest_path, sig_path, state, total_bytes, part_count, created_at, verified_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		`, setID, spec.BatchID, spec.TargetRepoID, spec.Format, srcSnapID, buildRes.Manifest.TargetSnapshotID,
			signerID, spec.RecipientID, buildRes.ManifestPath, buildRes.SigPath, state, buildRes.TotalBytes, len(buildRes.Manifest.Parts), now, verifiedAt); err != nil {
			return err
		}
		for _, p := range buildRes.Manifest.Parts {
			if err := insert(`
				INSERT INTO archive_parts(set_id, ordinal, name, bytes, sha256, remote_path, verified_at)
				VALUES(?,?,?,?,?,?,?)
			`, setID, p.Index, p.Name, p.Bytes, p.SHA256, filepath.Join(setDir, p.Name), verifiedAt); err != nil {
				return err
			}
		}
		meta, err := json.Marshal(map[string]any{
			"setId":            setID,
			"format":           spec.Format,
			"parts":            len(buildRes.Manifest.Parts),
			"totalBytes":       buildRes.TotalBytes,
			"signerId":         signerID,
			"targetSnapshotId": buildRes.Manifest.TargetSnapshotID,
			"manifestPath":     buildRes.ManifestPath,
		})
		if err != nil {
			return err
		}
		if err := insert(`
			INSERT INTO replicas(id, batch_id, repo_id, format, locator, state, meta_json)
			VALUES(?,?,?,?,?,?,?)
		`, replicaID, spec.BatchID, spec.TargetRepoID, spec.Format, setDir, state, string(meta)); err != nil {
			return err
		}
		if verifiedAt.Valid {
			if err := insert(`
				INSERT INTO checks(id, replica_id, kind, passed, checked_at, evidence_json)
				VALUES(?,?, 'archive_readback', 1, ?, ?)
			`, store.NewID("chk"), replicaID, verifiedAt.Int64, string(evidence)); err != nil {
				return err
			}
		}
		if spec.FlowID != "" && spec.StepID != "" {
			return insert(`
				INSERT INTO deliveries(flow_id, rev, step_id, target_id, batch_id, state, output_id, required)
				VALUES(?,?,?,?,?,?,?,1)
				ON CONFLICT(flow_id, step_id, target_id, batch_id) DO UPDATE SET state=excluded.state, output_id=excluded.output_id
			`, spec.FlowID, spec.FlowRev, spec.StepID, spec.TargetRepoID, spec.BatchID, state, replicaID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &ReplicateResult{
		BatchID:          spec.BatchID,
		TargetRepoID:     spec.TargetRepoID,
		ReplicaID:        replicaID,
		Mode:             "archive",
		Format:           spec.Format,
		TargetSnapshotID: buildRes.Manifest.TargetSnapshotID,
		ArchiveSetID:     setID,
		State:            state,
	}, nil
}

// EnsureSigningKey returns the owner's Ed25519 manifest signing keypair, creating and sealing it in Vault if absent.
func EnsureSigningKey(ctx context.Context, _ *store.DB, v *vault.Vault, ownerID string) (string, ed25519.PrivateKey, error) {
	var id string
	var priv ed25519.PrivateKey
	err := v.WithEnvelopeTx(ctx, func(tx *vault.EnvelopeTx) error {
		var keyVer int
		var wrapped, sealed []byte
		err := tx.QueryRowContext(ctx, `
			SELECT id, key_version, wrapped_key, sealed_private FROM signing_keys WHERE owner_id=? ORDER BY created_at DESC LIMIT 1
		`, ownerID).Scan(&id, &keyVer, &wrapped, &sealed)
		if err == nil {
			priv, err = tx.Open(vault.SigningTag(id), keyVer, wrapped, sealed)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var pub ed25519.PublicKey
		pub, priv, err = ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		id = store.NewID("sgn")
		kv, wk, sp, err := tx.Seal(vault.SigningTag(id), priv)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO signing_keys(id, owner_id, public_key_b64, key_version, wrapped_key, sealed_private, created_at)
			VALUES(?,?,?,?,?,?,?)
		`, id, ownerID, base64.StdEncoding.EncodeToString(pub), kv, wk, sp, store.NowMillis())
		return err
	})
	if err != nil {
		return "", nil, err
	}
	return id, priv, nil
}
