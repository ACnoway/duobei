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

func (p *replication) copyOnline(ctx context.Context, r *Runner, srcPass, dstPass string) (*ReplicateResult, error) {
	cacheDir := filepath.Join(r.agentCfg.WorkDir, "cache", "copy-"+p.TargetRepoID)
	probeIdentity := func() error {
		// A missing mount or replaced repository is not a request to initialize a new one.
		for _, repo := range []struct{ path, password, native string }{{p.source, srcPass, p.sourceNative}, {p.target, dstPass, p.targetNative}} {
			cfg, err := r.restic.ProbeReadOnly(ctx, repo.path, repo.password, cacheDir)
			if err != nil || cfg.ID != repo.native {
				return errors.New("cannot confirm scheduled repository identity")
			}
		}
		return nil
	}
	if p.pinned {
		if err := probeIdentity(); err != nil {
			return nil, err
		}
	}
	spec := engine.CopySpec{
		SrcRepoPath: p.source, SrcPassword: srcPass, DstRepoPath: p.target, DstPassword: dstPass,
		CacheDir: cacheDir, SourceSnapshotID: p.snapshot, InitTargetIfEmpty: !p.pinned,
	}
	if engine.IsRclone(p.target) {
		spec.BeforeCopy = func(ctx context.Context) error {
			if err := r.validateCopyPaths(p.source, p.target); err != nil {
				return err
			}
			// Listing snapshots may have taken a full network timeout. Check
			// both physical identities again immediately before the upload.
			if err := probeIdentity(); err != nil {
				return err
			}
			if !r.vault.IsUnlocked() {
				return vault.ErrVaultLocked
			}
			return p.checkCloudGrants(ctx, r.db.SQL)
		}
	}
	copyResult, err := r.restic.CopySnapshot(ctx, spec)
	if err != nil {
		// Never infer a transient failure from raw tool output or retry a cancelled job.
		p.transient = ctx.Err() == nil && copyResult != nil && (copyResult.RetryClass == "repo_locked" || copyResult.RetryClass == "timeout")
		return nil, err
	}
	if err := engine.ValidateSnapshotID(copyResult.TargetSnapshotID); err != nil {
		return nil, err
	}
	if engine.IsRclone(p.target) && len(copyResult.TargetSnapshotID) != 64 {
		return nil, engine.ErrInvalidSnapshotID
	}
	kind := "restic_copy_verify"
	if p.VerifyRead {
		if _, err := r.restic.CheckRepo(ctx, p.target, dstPass, cacheDir, true); err != nil {
			return nil, fmt.Errorf("post-copy readback check failed: %w", err)
		}
		kind = "restic_check_read_data"
	}
	// Recheck even on an already-present result: a remote name can be
	// remapped without changing its database locator or repository password.
	if engine.IsRclone(p.target) {
		if err := probeIdentity(); err != nil {
			return nil, err
		}
	}
	return p.recordOnline(ctx, r.db, copyResult.TargetSnapshotID, kind)
}

// Probe/list and upload can take minutes. A grant change in either interval
// invalidates this claim. No database connection is held across external I/O.
func (p *replication) checkCloudGrants(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) error {
	var valid bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM nodes n
		JOIN endpoints a ON a.node_id=n.id AND a.owner_id=n.owner_id AND a.kind='node_local'
		JOIN endpoints z ON z.node_id=n.id AND z.owner_id=n.owner_id AND z.kind='node_local'
		JOIN repositories src ON src.endpoint_id=a.id AND src.detached_at IS NULL
		JOIN repositories dst ON dst.endpoint_id=z.id AND dst.detached_at IS NULL AND dst.can_write=1
		JOIN credentials c ON c.id=src.secret_ref AND c.owner_id=n.owner_id AND c.revoked_at IS NULL
		JOIN credentials d ON d.id=dst.secret_ref AND d.owner_id=n.owner_id AND d.revoked_at IS NULL
		WHERE n.id=? AND n.owner_id=? AND n.is_local=1 AND n.revoked_at IS NULL
		AND src.id=? AND src.locator=? AND src.native_id=? AND src.grant_rev=? AND c.id=? AND c.version=?
		AND dst.id=? AND dst.locator=? AND dst.native_id=? AND dst.grant_rev=? AND d.id=? AND d.version=?)`, p.RunnerNodeID, p.owner,
		p.SourceRepoID, p.source, p.sourceNative, p.srcGrant, p.srcSecret, p.srcVersion,
		p.TargetRepoID, p.target, p.targetNative, p.dstGrant, p.dstSecret, p.dstVersion).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return store.ErrConflict
	}
	return nil
}

func (p *replication) recordOnline(ctx context.Context, db *store.DB, targetID, kind string) (*ReplicateResult, error) {
	result := &ReplicateResult{BatchID: p.BatchID, TargetRepoID: p.TargetRepoID, Mode: "online",
		Format: "restic", TargetSnapshotID: targetID, State: "verified"}
	meta, err := json.Marshal(map[string]string{"sourceSnapshotId": p.snapshot, "mode": "online"})
	if err != nil {
		return nil, err
	}
	evidence, err := json.Marshal(map[string]string{"sourceSnapshotId": p.snapshot, "targetSnapshotId": targetID})
	if err != nil {
		return nil, err
	}
	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		if engine.IsRclone(p.target) {
			if err := p.checkCloudGrants(ctx, tx); err != nil {
				return err
			}
		}
		// A retry may reuse the same snapshot, never a different batch's record.
		err := tx.QueryRowContext(ctx, `
			INSERT INTO replicas(id,batch_id,repo_id,format,locator,state,meta_json)
			VALUES(?,?,?,'restic',?,'verified',?)
			ON CONFLICT(repo_id,locator) DO UPDATE SET state='verified'
			WHERE replicas.batch_id=excluded.batch_id AND replicas.format='restic'
			AND replicas.state NOT IN ('forgotten','incomplete') RETURNING id`,
			store.NewID("rpl"), p.BatchID, p.TargetRepoID, targetID, string(meta)).Scan(&result.ReplicaID)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("target snapshot conflicts with the indexed replica")
		}
		if err != nil {
			return err
		}
		if err := replicationRow(tx.ExecContext(ctx, `INSERT INTO checks(id,replica_id,kind,passed,checked_at,evidence_json)
			VALUES(?,?,?,1,?,?)`, store.NewID("chk"), result.ReplicaID, kind, store.NowMillis(), string(evidence))); err != nil {
			return err
		}
		return p.finish(ctx, tx, result)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (p *replication) copyArchive(ctx context.Context, r *Runner, srcPass string) (*ReplicateResult, error) {
	spec := p.ReplicationSpec
	if spec.BatchID == "." || !filepath.IsLocal(spec.BatchID) || filepath.Base(spec.BatchID) != spec.BatchID {
		return nil, archive.ErrUnsafeArchivePath
	}
	signerID, privKey, err := EnsureSigningKey(ctx, r.db, r.vault, p.owner)
	if err != nil {
		return nil, err
	}

	setID := store.NewID("set")
	setDir := filepath.Join(p.target, "archives", spec.BatchID, setID)
	if resolved, err := agent.CanonicalPath(setDir); err != nil || resolved != setDir {
		return nil, archive.ErrUnsafeArchivePath
	}
	build := archive.BuildSpec{
		SetID:              setID,
		BatchID:            spec.BatchID,
		CapturedAt:         time.UnixMilli(p.capturedAt).UTC(),
		Format:             spec.Format,
		AllowPlaintext:     spec.AllowPlaintext,
		SrcRepoPath:        p.source,
		SrcRepoPassword:    srcPass,
		SourceSnapshotID:   p.snapshot,
		OutputSetDir:       setDir,
		WorkDir:            r.agentCfg.WorkDir,
		MaxPartBytes:       spec.MaxPartBytes,
		AgeRecipientPubKey: spec.AgeRecipientPubKey,
		RecipientID:        spec.RecipientID,
		TargetRepoPassword: spec.TargetRepoPassword,
		SignerID:           signerID,
		SigningPrivKey:     privKey,
	}
	buildRes, err := archive.BuildSignedArchiveSet(ctx, r.restic, build)
	if err != nil {
		return nil, err
	}
	return p.recordArchiveReplica(ctx, r.db, build, buildRes)
}

// Verify final storage before starting the transaction. A failed readback or
// evidence write must not publish the set, replica or delivery as verified.
func (spec *replication) recordArchiveReplica(ctx context.Context, db *store.DB, build archive.BuildSpec, buildRes *archive.BuildResult) (*ReplicateResult, error) {
	setID, setDir, srcSnapID, signerID := build.SetID, build.OutputSetDir, build.SourceSnapshotID, build.SignerID
	m := buildRes.Manifest
	if m.SetID != setID || m.BatchID != spec.BatchID || m.SourceSnapshotID != srcSnapID || m.Format != spec.Format ||
		m.CapturedAt != build.CapturedAt.UTC().Format(time.RFC3339) || m.SignerID != signerID || m.RecipientID != spec.RecipientID {
		return nil, errors.New("archive identity does not match replication request")
	}
	var pubB64 string
	if err := db.SQL.QueryRowContext(ctx, `SELECT public_key_b64 FROM signing_keys WHERE id=? AND owner_id=?`, signerID, spec.owner).Scan(&pubB64); err != nil {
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
	result := &ReplicateResult{
		BatchID:          spec.BatchID,
		TargetRepoID:     spec.TargetRepoID,
		ReplicaID:        replicaID,
		Mode:             "archive",
		Format:           spec.Format,
		TargetSnapshotID: buildRes.Manifest.TargetSnapshotID,
		ArchiveSetID:     setID,
		State:            state,
	}
	err := db.WithTx(ctx, func(tx *sql.Tx) error {
		// Recheck the owner, destination and pinned signer after a long read.
		var locator string
		if err := tx.QueryRowContext(ctx, `SELECT r.locator FROM repositories r JOIN endpoints e ON e.id=r.endpoint_id
			JOIN signing_keys sk ON sk.owner_id=e.owner_id AND sk.id=? AND sk.public_key_b64=?
			WHERE r.id=? AND e.owner_id=? AND r.can_write=1 AND r.detached_at IS NULL`,
			signerID, pubB64, spec.TargetRepoID, spec.owner).Scan(&locator); err != nil {
			return err
		}
		if setDir != filepath.Join(locator, "archives", spec.BatchID, setID) {
			return archive.ErrUnsafeArchivePath
		}
		insert := func(query string, args ...any) error {
			return replicationRow(tx.ExecContext(ctx, query, args...))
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
		return spec.finish(ctx, tx, result)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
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
