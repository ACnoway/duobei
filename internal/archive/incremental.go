package archive

import (
	"archive/tar"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/klauspost/compress/zstd"

	"github.com/ACnoway/duobei/internal/store"
)

const (
	ChainEngineNativeDelta = "native_delta"
	ChainEngineDuplicity   = "duplicity"
)

var (
	ErrChainVersionBroken = errors.New("incremental archive chain has missing or corrupted predecessor")
	ErrChainVersionMissing = errors.New("requested chain version not found")
)

// FileFingerprint captures the deterministic state of a file in an archive chain version.
type FileFingerprint struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Mode   uint32 `json:"mode"`
	SHA256 string `json:"sha256"`
}

// ChainManifest is an Ed25519-signed, offline-recoverable manifest for one version
// inside an incremental archive chain.
type ChainManifest struct {
	Schema           int               `json:"schema"`
	Engine           string            `json:"engine"` // native_delta | duplicity
	ChainID          string            `json:"chainId"`
	VersionNo        int               `json:"versionNo"`
	Kind             string            `json:"kind"` // full | incremental
	BaseVersionNo    int               `json:"baseVersionNo"`
	PredecessorSetID string            `json:"predecessorSetId,omitempty"`
	SetID            string            `json:"setId"`
	BatchID          string            `json:"batchId"`
	CapturedAt       string            `json:"capturedAt"`
	Format           string            `json:"format"` // tar_zst | tar_zst_age
	RecipientID      string            `json:"recipientId,omitempty"`
	SignerID         string            `json:"signerId"`
	Files            []FileFingerprint `json:"files"`
	ChangedPaths     []string          `json:"changedPaths"`
	DeletedPaths     []string          `json:"deletedPaths"`
	Parts            []PartMeta        `json:"parts"`
}

type ArchiveChain struct {
	ID                string `json:"id"`
	OwnerID           string `json:"ownerId"`
	RepoID            string `json:"repoId"`
	Name              string `json:"name"`
	Engine            string `json:"engine"`
	Format            string `json:"format"`
	FullIntervalDays  int    `json:"fullIntervalDays"`
	MaxIncrementals   int    `json:"maxIncrementals"`
	State             string `json:"state"`
	LastFullReplicaID string `json:"lastFullReplicaId,omitempty"`
	LastFullAt        *int64 `json:"lastFullAt,omitempty"`
	LatestReplicaID   string `json:"latestReplicaId,omitempty"`
	IncrementCount    int    `json:"incrementCount"`
	BaseDir           string `json:"baseDir"`
	CreatedAt         int64  `json:"createdAt"`
}

type AppendChainSpec struct {
	ChainID            string
	BatchID            string
	SourceDir          string
	BaseDir            string
	Format             string // tar_zst | tar_zst_age
	AllowPlaintext     bool
	ForceNewBaseline   bool
	FullIntervalDays   int
	MaxIncrementals    int
	MaxPartBytes       int64
	AgeRecipientPubKey string
	RecipientID        string
	SignerID           string
	SigningPrivKey     ed25519.PrivateKey
	CapturedAt         time.Time
}

type AppendChainResult struct {
	Manifest      ChainManifest `json:"manifest"`
	VersionDir    string        `json:"versionDir"`
	TotalBytes    int64         `json:"totalBytes"`
	ChangedFiles  int           `json:"changedFiles"`
	DeletedFiles  int           `json:"deletedFiles"`
	StartedFull   bool          `json:"startedFull"`
	RolloverCause string        `json:"rolloverCause,omitempty"`
}

type ChainVersionStatus struct {
	VersionNo        int      `json:"versionNo"`
	SetID            string   `json:"setId"`
	BatchID          string   `json:"batchId"`
	Kind             string   `json:"kind"`
	BaseVersionNo    int      `json:"baseVersionNo"`
	VersionDir       string   `json:"versionDir"`
	State            string   `json:"state"` // healthy | broken
	MissingOrCorrupt []string `json:"missingOrCorrupt,omitempty"`
	BrokenCause      string   `json:"brokenCause,omitempty"`
}

type ChainImpactReport struct {
	ChainID           string               `json:"chainId"`
	BaseDir           string               `json:"baseDir"`
	OverallState      string               `json:"overallState"` // healthy | degraded | broken
	Versions          []ChainVersionStatus `json:"versions"`
	HealthyVersions   []int                `json:"healthyVersions"`
	AffectedVersions  []int                `json:"affectedVersions"`
	NeedsNewBaseline  bool                 `json:"needsNewBaseline"`
}

type RestoreChainSpec struct {
	ChainDir         string
	VersionNo        int
	TargetDir        string
	WorkDir          string
	TrustedPublicKey ed25519.PublicKey
	AgePrivateKey    string
}

type RestoreChainResult struct {
	ChainID        string `json:"chainId"`
	VersionNo      int    `json:"versionNo"`
	BaseVersionNo  int    `json:"baseVersionNo"`
	ReplayedSteps  int    `json:"replayedSteps"`
	RestoredFiles  int    `json:"restoredFiles"`
	TargetDir      string `json:"targetDir"`
}

type DuplicityProbe struct {
	Available bool   `json:"available"`
	Version   string `json:"version,omitempty"`
	Note      string `json:"note"`
}

// ProbeDuplicity checks whether native Duplicity is available on the host and records
// compatibility status alongside the built-in native_delta offline-recoverable chain engine.
func ProbeDuplicity(ctx context.Context) DuplicityProbe {
	path, err := exec.LookPath("duplicity")
	if err != nil {
		return DuplicityProbe{
			Available: false,
			Note:      "duplicity 未安装；默认使用内置离线可恢复的 native_delta（tar+zstd+age+Ed25519 签名链）引擎。",
		}
	}
	out, err := exec.CommandContext(ctx, path, "--version").CombinedOutput()
	if err != nil {
		return DuplicityProbe{
			Available: false,
			Note:      fmt.Sprintf("duplicity 探测失败: %v；回退到 native_delta 引擎。", err),
		}
	}
	return DuplicityProbe{
		Available: true,
		Version:   strings.TrimSpace(string(out)),
		Note:      "duplicity 可用；同时支持内置 native_delta 签名增量链。",
	}
}

// AppendChainVersion appends either a full baseline or an incremental delta version
// into <BaseDir>/<ChainID>/vNNNN-<setId>/ with Ed25519 signed ChainManifest.
// It NEVER alters or rewrites any previous version's files or broken state when starting a new full baseline.
func AppendChainVersion(ctx context.Context, spec AppendChainSpec) (*AppendChainResult, error) {
	if strings.TrimSpace(spec.ChainID) == "" {
		return nil, errors.New("chainId is required")
	}
	if strings.TrimSpace(spec.SourceDir) == "" {
		return nil, errors.New("sourceDir is required")
	}
	if len(spec.SigningPrivKey) != ed25519.PrivateKeySize {
		return nil, errors.New("valid Ed25519 signing private key is required")
	}
	if spec.Format == "" {
		spec.Format = FormatTarZstAge
	}
	if spec.Format == FormatTarZst && !spec.AllowPlaintext {
		return nil, ErrPlaintextNotAllowed
	}
	if spec.Format != FormatTarZst && spec.Format != FormatTarZstAge {
		return nil, fmt.Errorf("unsupported chain archive format %q", spec.Format)
	}
	if spec.FullIntervalDays <= 0 {
		spec.FullIntervalDays = 7
	}
	if spec.MaxIncrementals <= 0 {
		spec.MaxIncrementals = 6
	}
	if spec.MaxPartBytes <= 0 {
		spec.MaxPartBytes = 64 << 20
	}
	now := spec.CapturedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}

	chainDir := filepath.Join(spec.BaseDir, spec.ChainID)
	if err := os.MkdirAll(chainDir, 0o750); err != nil {
		return nil, err
	}

	pubKey := spec.SigningPrivKey.Public().(ed25519.PublicKey)
	existing, err := loadAllChainManifests(chainDir, pubKey)
	if err != nil {
		return nil, err
	}

	nextVersion := 1
	var prev *loadedChainVersion
	var lastFull *loadedChainVersion
	if len(existing) > 0 {
		prev = existing[len(existing)-1]
		nextVersion = prev.Manifest.VersionNo + 1
		for i := len(existing) - 1; i >= 0; i-- {
			if existing[i].Manifest.Kind == "full" {
				lastFull = existing[i]
				break
			}
		}
	}

	// Determine whether we must start a new full baseline
	startFull := false
	rolloverCause := ""
	if prev == nil || lastFull == nil {
		startFull = true
		rolloverCause = "initial_baseline"
	} else if spec.ForceNewBaseline {
		startFull = true
		rolloverCause = "forced_new_baseline"
	} else {
		incCount := prev.Manifest.VersionNo - lastFull.Manifest.VersionNo
		if incCount >= spec.MaxIncrementals {
			startFull = true
			rolloverCause = fmt.Sprintf("max_incrementals_reached (%d/%d)", incCount, spec.MaxIncrementals)
		} else if tFull, err := time.Parse(time.RFC3339, lastFull.Manifest.CapturedAt); err == nil {
			if now.Sub(tFull) >= time.Duration(spec.FullIntervalDays)*24*time.Hour {
				startFull = true
				rolloverCause = fmt.Sprintf("full_interval_days_elapsed (%dd)", spec.FullIntervalDays)
			}
		}
	}

	// Also inspect predecessor health: if the previous chain segment is broken, start a new full baseline
	// without modifying any previous version files.
	if !startFull && prev != nil {
		impact, _ := InspectChainImpact(chainDir, pubKey)
		if impact != nil {
			for _, vs := range impact.Versions {
				if vs.VersionNo == prev.Manifest.VersionNo && vs.State != "healthy" {
					startFull = true
					rolloverCause = "predecessor_broken_new_baseline"
					break
				}
			}
		}
	}

	// Scan current source directory deterministically
	currentFiles, err := scanSourceTree(spec.SourceDir)
	if err != nil {
		return nil, err
	}

	var changedPaths []string
	var deletedPaths []string
	if startFull {
		for _, f := range currentFiles {
			changedPaths = append(changedPaths, f.Path)
		}
	} else {
		prevMap := make(map[string]FileFingerprint, len(prev.Manifest.Files))
		for _, f := range prev.Manifest.Files {
			prevMap[f.Path] = f
		}
		curMap := make(map[string]FileFingerprint, len(currentFiles))
		for _, f := range currentFiles {
			curMap[f.Path] = f
			old, ok := prevMap[f.Path]
			if !ok || old.SHA256 != f.SHA256 || old.Size != f.Size || old.Mode != f.Mode {
				changedPaths = append(changedPaths, f.Path)
			}
		}
		for p := range prevMap {
			if _, ok := curMap[p]; !ok {
				deletedPaths = append(deletedPaths, p)
			}
		}
		sort.Strings(changedPaths)
		sort.Strings(deletedPaths)
	}

	setID := store.NewID("cset")
	batchID := spec.BatchID
	if batchID == "" {
		batchID = store.NewID("bat")
	}
	verDirName := fmt.Sprintf("v%04d-%s", nextVersion, setID)
	verDir := filepath.Join(chainDir, verDirName)
	if err := os.MkdirAll(verDir, 0o750); err != nil {
		return nil, err
	}

	// Write only changedPaths into tar -> zstd -> [age] -> split parts
	splitter := newPartSplitter(verDir, spec.MaxPartBytes)
	var streamErr error
	switch spec.Format {
	case FormatTarZst:
		zw, err := zstd.NewWriter(splitter)
		if err != nil {
			return nil, err
		}
		streamErr = writeSelectedTar(spec.SourceDir, changedPaths, zw)
		if closeErr := zw.Close(); closeErr != nil && streamErr == nil {
			streamErr = closeErr
		}
	case FormatTarZstAge:
		recipient, err := age.ParseX25519Recipient(strings.TrimSpace(spec.AgeRecipientPubKey))
		if err != nil {
			return nil, fmt.Errorf("invalid age recipient public key: %w", err)
		}
		aw, err := age.Encrypt(splitter, recipient)
		if err != nil {
			return nil, err
		}
		zw, err := zstd.NewWriter(aw)
		if err != nil {
			return nil, err
		}
		streamErr = writeSelectedTar(spec.SourceDir, changedPaths, zw)
		if closeErr := zw.Close(); closeErr != nil && streamErr == nil {
			streamErr = closeErr
		}
		if closeErr := aw.Close(); closeErr != nil && streamErr == nil {
			streamErr = closeErr
		}
	}
	if closeErr := splitter.Close(); closeErr != nil && streamErr == nil {
		streamErr = closeErr
	}
	if streamErr != nil {
		_ = os.RemoveAll(verDir)
		return nil, streamErr
	}

	kind := "incremental"
	baseVer := 0
	predSetID := ""
	if startFull {
		kind = "full"
		baseVer = nextVersion
	} else {
		baseVer = prev.Manifest.BaseVersionNo
		predSetID = prev.Manifest.SetID
	}

	manifest := ChainManifest{
		Schema:           1,
		Engine:           ChainEngineNativeDelta,
		ChainID:          spec.ChainID,
		VersionNo:        nextVersion,
		Kind:             kind,
		BaseVersionNo:    baseVer,
		PredecessorSetID: predSetID,
		SetID:            setID,
		BatchID:          batchID,
		CapturedAt:       now.UTC().Format(time.RFC3339),
		Format:           spec.Format,
		RecipientID:      spec.RecipientID,
		SignerID:         spec.SignerID,
		Files:            currentFiles,
		ChangedPaths:     changedPaths,
		DeletedPaths:     deletedPaths,
		Parts:            splitter.parts,
	}
	if manifest.ChangedPaths == nil {
		manifest.ChangedPaths = []string{}
	}
	if manifest.DeletedPaths == nil {
		manifest.DeletedPaths = []string{}
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	sig := ed25519.Sign(spec.SigningPrivKey, manifestBytes)
	if err := os.WriteFile(filepath.Join(verDir, "manifest.json"), manifestBytes, 0o640); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(verDir, "manifest.sig"), []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o640); err != nil {
		return nil, err
	}

	var totalBytes int64
	for _, p := range splitter.parts {
		totalBytes += p.Bytes
	}
	return &AppendChainResult{
		Manifest:      manifest,
		VersionDir:    verDir,
		TotalBytes:    totalBytes,
		ChangedFiles:  len(changedPaths),
		DeletedFiles:  len(deletedPaths),
		StartedFull:   startFull,
		RolloverCause: rolloverCause,
	}, nil
}

// InspectChainImpact verifies signatures and all part hashes across every version in a chain directory.
// If any version has a missing or tampered part, that version and every dependent incremental in the same
// segment are marked broken, while unaffected earlier versions and subsequent fresh full baselines stay healthy.
func InspectChainImpact(chainDir string, trustedPubKey ed25519.PublicKey) (*ChainImpactReport, error) {
	entries, err := os.ReadDir(chainDir)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), "v") {
			dirs = append(dirs, filepath.Join(chainDir, e.Name()))
		}
	}
	sort.Strings(dirs)

	report := &ChainImpactReport{
		ChainID:          filepath.Base(chainDir),
		BaseDir:          chainDir,
		OverallState:     "healthy",
		Versions:         []ChainVersionStatus{},
		HealthyVersions:  []int{},
		AffectedVersions: []int{},
	}

	// Track per-version local verification first
	type verCheck struct {
		dir      string
		manifest *ChainManifest
		localErr string
		badParts []string
	}
	var checks []verCheck
	for _, d := range dirs {
		m, err := verifyAndLoadChainManifest(d, trustedPubKey)
		if err != nil {
			checks = append(checks, verCheck{dir: d, localErr: err.Error()})
			continue
		}
		badParts := verifyChainParts(d, m.Parts)
		localErr := ""
		if len(badParts) > 0 {
			localErr = fmt.Sprintf("missing or corrupt parts: %s", strings.Join(badParts, ", "))
		}
		checks = append(checks, verCheck{
			dir:      d,
			manifest: m,
			localErr: localErr,
			badParts: badParts,
		})
	}

	// Propagate breakage strictly along predecessor dependencies within each baseline segment
	stateByVer := make(map[int]string)
	causeByVer := make(map[int]string)

	for _, c := range checks {
		if c.manifest == nil {
			report.Versions = append(report.Versions, ChainVersionStatus{
				VersionDir:  c.dir,
				State:       "broken",
				BrokenCause: c.localErr,
			})
			report.OverallState = "degraded"
			report.NeedsNewBaseline = true
			continue
		}
		vs := ChainVersionStatus{
			VersionNo:        c.manifest.VersionNo,
			SetID:            c.manifest.SetID,
			BatchID:          c.manifest.BatchID,
			Kind:             c.manifest.Kind,
			BaseVersionNo:    c.manifest.BaseVersionNo,
			VersionDir:       c.dir,
			State:            "healthy",
			MissingOrCorrupt: c.badParts,
		}
		if c.localErr != "" {
			vs.State = "broken"
			vs.BrokenCause = fmt.Sprintf("v%d %s", c.manifest.VersionNo, c.localErr)
		} else if c.manifest.Kind == "incremental" {
			predVer := c.manifest.VersionNo - 1
			if stateByVer[predVer] != "healthy" {
				vs.State = "broken"
				if causeByVer[predVer] != "" {
					vs.BrokenCause = fmt.Sprintf("depends on broken predecessor (%s)", causeByVer[predVer])
				} else {
					vs.BrokenCause = fmt.Sprintf("predecessor v%d missing or broken", predVer)
				}
			}
		}
		stateByVer[vs.VersionNo] = vs.State
		causeByVer[vs.VersionNo] = vs.BrokenCause
		report.Versions = append(report.Versions, vs)
		if vs.State == "healthy" {
			report.HealthyVersions = append(report.HealthyVersions, vs.VersionNo)
		} else {
			report.AffectedVersions = append(report.AffectedVersions, vs.VersionNo)
		}
	}

	if len(report.AffectedVersions) > 0 {
		if len(report.HealthyVersions) == 0 {
			report.OverallState = "broken"
		} else {
			report.OverallState = "degraded"
		}
		// Needs new baseline if the latest version is broken
		if len(report.Versions) > 0 && report.Versions[len(report.Versions)-1].State != "healthy" {
			report.NeedsNewBaseline = true
		}
	}
	return report, nil
}

// RestoreChainVersion restores ANY healthy version (including an intermediate version) from
// a chain directory on a clean machine with ZERO local cache by replaying baseVersionNo..targetVersionNo.
func RestoreChainVersion(ctx context.Context, spec RestoreChainSpec) (*RestoreChainResult, error) {
	if spec.VersionNo <= 0 {
		return nil, errors.New("versionNo must be > 0")
	}
	if len(spec.TrustedPublicKey) != ed25519.PublicKeySize {
		return nil, errors.New("trusted Ed25519 public key is required")
	}
	if err := ensureEmptyDir(spec.TargetDir); err != nil {
		return nil, err
	}

	versions, err := loadAllChainManifests(spec.ChainDir, spec.TrustedPublicKey)
	if err != nil {
		return nil, err
	}
	byVer := make(map[int]*loadedChainVersion, len(versions))
	for _, v := range versions {
		byVer[v.Manifest.VersionNo] = v
	}
	target, ok := byVer[spec.VersionNo]
	if !ok {
		return nil, fmt.Errorf("%w: v%d", ErrChainVersionMissing, spec.VersionNo)
	}

	// Build exact replay chain from target.Manifest.BaseVersionNo .. target.Manifest.VersionNo
	replay := make([]*loadedChainVersion, 0, target.Manifest.VersionNo-target.Manifest.BaseVersionNo+1)
	for vn := target.Manifest.BaseVersionNo; vn <= target.Manifest.VersionNo; vn++ {
		v, exists := byVer[vn]
		if !exists {
			return nil, fmt.Errorf("%w: missing v%d required for v%d", ErrChainVersionBroken, vn, spec.VersionNo)
		}
		if bad := verifyChainParts(v.Dir, v.Manifest.Parts); len(bad) > 0 {
			return nil, fmt.Errorf("%w: v%d bad parts: %s", ErrChainVersionBroken, vn, strings.Join(bad, ", "))
		}
		replay = append(replay, v)
	}

	for _, step := range replay {
		// Remove paths deleted in this version
		for _, delRel := range step.Manifest.DeletedPaths {
			if err := validateSafeRelPath(delRel); err != nil {
				return nil, err
			}
			_ = os.Remove(filepath.Join(spec.TargetDir, filepath.FromSlash(delRel)))
		}
		// Extract added/changed files from this version's parts
		if len(step.Manifest.Parts) > 0 {
			if err := extractChainParts(step.Dir, step.Manifest, spec.TargetDir, spec.AgePrivateKey); err != nil {
				return nil, fmt.Errorf("replay v%d: %w", step.Manifest.VersionNo, err)
			}
		}
	}

	// Final cryptographic verification: every file in target.Manifest.Files must match SHA-256!
	for _, want := range target.Manifest.Files {
		if err := validateSafeRelPath(want.Path); err != nil {
			return nil, err
		}
		abs := filepath.Join(spec.TargetDir, filepath.FromSlash(want.Path))
		gotHash, err := fileSHA256(abs)
		if err != nil {
			return nil, fmt.Errorf("verify restored file %s: %w", want.Path, err)
		}
		if gotHash != want.SHA256 {
			return nil, fmt.Errorf("restored file %s sha256 mismatch: want %s got %s", want.Path, want.SHA256, gotHash)
		}
	}

	return &RestoreChainResult{
		ChainID:       target.Manifest.ChainID,
		VersionNo:     target.Manifest.VersionNo,
		BaseVersionNo: target.Manifest.BaseVersionNo,
		ReplayedSteps: len(replay),
		RestoredFiles: len(target.Manifest.Files),
		TargetDir:     spec.TargetDir,
	}, nil
}

// RecordChainVersionDB persists a newly appended chain version into batches, replicas, chain_members,
// and archive_chains so P4 auto-cleanup guardrails automatically protect all predecessors & baselines.
func RecordChainVersionDB(ctx context.Context, db *store.DB, chainID, flowID, repoID string, appRes *AppendChainResult) (replicaID string, err error) {
	now := store.NowMillis()
	replicaID = store.NewID("rpl")
	batchID := appRes.Manifest.BatchID

	err = db.WithTx(ctx, func(tx *sql.Tx) error {
		// Ensure batch exists
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM batches WHERE id=?`, batchID).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			var flw sql.NullString
			if flowID != "" {
				flw = sql.NullString{String: flowID, Valid: true}
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO batches(id, flow_id, captured_at, complete, provenance)
				VALUES(?, ?, ?, 1, 'duobei')
			`, batchID, flw, now); err != nil {
				return err
			}
		}

		// Find predecessor replica ID from archive_chains if incremental
		var predReplica sql.NullString
		var prevFullReplica sql.NullString
		var prevFullAt sql.NullInt64
		var incCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT latest_replica_id, last_full_replica_id, last_full_at, increment_count
			FROM archive_chains WHERE id=?
		`, chainID).Scan(&predReplica, &prevFullReplica, &prevFullAt, &incCount); err != nil {
			return err
		}

		metaJSON := fmt.Sprintf(`{"chainId":%q,"versionNo":%d,"kind":%q,"bytes":%d}`, chainID, appRes.Manifest.VersionNo, appRes.Manifest.Kind, appRes.TotalBytes)
		var parentRep sql.NullString
		if appRes.Manifest.Kind == "incremental" {
			parentRep = predReplica
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO replicas(id, batch_id, repo_id, format, locator, parent_replica, state, meta_json)
			VALUES(?, ?, ?, ?, ?, ?, 'verified', ?)
		`, replicaID, batchID, repoID, appRes.Manifest.Format, appRes.VersionDir, parentRep, metaJSON); err != nil {
			return err
		}

		if appRes.Manifest.Kind == "full" {
			// Full baseline has NULL predecessor so new baseline does not depend on old broken chains
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO chain_members(chain_id, replica_id, version_no, predecessor_replica_id)
				VALUES(?, ?, ?, NULL)
			`, chainID, replicaID, appRes.Manifest.VersionNo); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE archive_chains
				SET last_full_replica_id=?, last_full_at=?, latest_replica_id=?, increment_count=0, state='active'
				WHERE id=?
			`, replicaID, now, replicaID, chainID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO chain_members(chain_id, replica_id, version_no, predecessor_replica_id)
				VALUES(?, ?, ?, ?)
			`, chainID, replicaID, appRes.Manifest.VersionNo, predReplica); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE archive_chains
				SET latest_replica_id=?, increment_count=?
				WHERE id=?
			`, replicaID, incCount+1, chainID); err != nil {
				return err
			}
		}
		return nil
	})
	return replicaID, err
}

// --- internal helpers ---

type loadedChainVersion struct {
	Dir      string
	Manifest ChainManifest
}

func loadAllChainManifests(chainDir string, pubKey ed25519.PublicKey) ([]*loadedChainVersion, error) {
	entries, err := os.ReadDir(chainDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*loadedChainVersion
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "v") {
			continue
		}
		dir := filepath.Join(chainDir, e.Name())
		m, err := verifyAndLoadChainManifest(dir, pubKey)
		if err != nil {
			continue
		}
		out = append(out, &loadedChainVersion{Dir: dir, Manifest: *m})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Manifest.VersionNo < out[j].Manifest.VersionNo
	})
	return out, nil
}

func verifyAndLoadChainManifest(verDir string, trustedPubKey ed25519.PublicKey) (*ChainManifest, error) {
	mBytes, err := os.ReadFile(filepath.Join(verDir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	if len(mBytes) > maxManifestBytes {
		return nil, errors.New("chain manifest exceeds size limit")
	}
	sigB64, err := os.ReadFile(filepath.Join(verDir, "manifest.sig"))
	if err != nil {
		return nil, err
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sigB64)))
	if err != nil || !ed25519.Verify(trustedPubKey, mBytes, sig) {
		return nil, ErrSignatureInvalid
	}
	var m ChainManifest
	if err := json.Unmarshal(mBytes, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func verifyChainParts(verDir string, parts []PartMeta) []string {
	var bad []string
	for i, p := range parts {
		if p.Index != i+1 || strings.ContainsAny(p.Name, `/\`) || p.Name == "" {
			bad = append(bad, p.Name)
			continue
		}
		fullPath := filepath.Join(verDir, p.Name)
		st, err := os.Stat(fullPath)
		if err != nil || st.Size() != p.Bytes {
			bad = append(bad, p.Name)
			continue
		}
		got, err := fileSHA256(fullPath)
		if err != nil || got != p.SHA256 {
			bad = append(bad, p.Name)
		}
	}
	return bad
}

func scanSourceTree(root string) ([]FileFingerprint, error) {
	var files []FileFingerprint
	err := filepath.Walk(root, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		h, err := fileSHA256(p)
		if err != nil {
			return err
		}
		files = append(files, FileFingerprint{
			Path:   rel,
			Size:   info.Size(),
			Mode:   uint32(info.Mode().Perm()),
			SHA256: h,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

func writeSelectedTar(root string, relPaths []string, w io.Writer) error {
	tw := tar.NewWriter(w)
	defer tw.Close()
	sorted := append([]string(nil), relPaths...)
	sort.Strings(sorted)
	for _, rel := range sorted {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Stat(abs)
		if err != nil {
			return err
		}
		hdr := &tar.Header{
			Name:    rel,
			Size:    info.Size(),
			Mode:    int64(info.Mode().Perm()),
			ModTime: info.ModTime().UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		f, err := os.Open(abs)
		if err != nil {
			return err
		}
		if _, err := io.Copy(tw, f); err != nil {
			_ = f.Close()
			return err
		}
		_ = f.Close()
	}
	return tw.Close()
}

func extractChainParts(verDir string, m ChainManifest, targetDir, agePrivateKey string) error {
	// Concatenate verified parts sequentially via io.MultiReader
	readers := make([]io.Reader, 0, len(m.Parts))
	files := make([]*os.File, 0, len(m.Parts))
	defer func() {
		for _, f := range files {
			_ = f.Close()
		}
	}()
	for _, p := range m.Parts {
		f, err := os.Open(filepath.Join(verDir, p.Name))
		if err != nil {
			return err
		}
		files = append(files, f)
		readers = append(readers, f)
	}
	var stream io.Reader = io.MultiReader(readers...)
	if m.Format == FormatTarZstAge {
		id, err := age.ParseX25519Identity(strings.TrimSpace(agePrivateKey))
		if err != nil {
			return fmt.Errorf("invalid age identity key: %w", err)
		}
		dec, err := age.Decrypt(stream, id)
		if err != nil {
			return err
		}
		stream = dec
	}
	zr, err := zstd.NewReader(stream)
	if err != nil {
		return err
	}
	defer zr.Close()

	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink || hdr.Typeflag == tar.TypeChar || hdr.Typeflag == tar.TypeBlock || hdr.Typeflag == tar.TypeFifo {
			return fmt.Errorf("%w: disallowed tar entry type for %s", ErrUnsafeArchivePath, hdr.Name)
		}
		if err := validateSafeRelPath(hdr.Name); err != nil {
			return err
		}
		dst := filepath.Join(targetDir, filepath.FromSlash(hdr.Name))
		if hdr.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(dst, 0o750); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return err
		}
		// Non-executable by default (strip execute bits for safety during offline restore)
		mode := os.FileMode(hdr.Mode) & 0o666
		if mode == 0 {
			mode = 0o640
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, tr); err != nil {
			_ = out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
	}
	return nil
}

func validateSafeRelPath(rel string) error {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) {
		return fmt.Errorf("%w: %s", ErrUnsafeArchivePath, rel)
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) || filepath.IsAbs(clean) {
		return fmt.Errorf("%w: %s", ErrUnsafeArchivePath, rel)
	}
	return nil
}

func ensureEmptyDir(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("restore target directory %s must be empty", dir)
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
