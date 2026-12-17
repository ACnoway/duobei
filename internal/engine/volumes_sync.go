package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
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

	"github.com/ACnoway/duobei/internal/store"
)

const (
	SyncEngineRclone = "rclone"
	SyncEngineRsync  = "rsync"

	SyncModeCopy   = "copy"
	SyncModeMirror = "mirror"
)

var (
	ErrSnapshotRepoForbidden = errors.New("snapshot repository path cannot be used as a raw file sync source or target")
	ErrMirrorPreviewRequired = errors.New("mirror mode requires a matching confirmed preview digest before execution")
	ErrMirrorPreviewStale    = errors.New("mirror preview is stale because source or target changed since preview")
	ErrVolumeOverwriteDenied = errors.New("docker named volume rebuild must target a new volume name")
)

// --- Docker Named Volume Export & Safe Rebuild ---

type VolumeExportSpec struct {
	VolumeName  string
	OutputTar   string
	HelperImage string // default: alpine:3.20
	Timeout     time.Duration
}

type VolumeRebuildSpec struct {
	SourceVolumeName string // optional; if set, TargetVolumeName must differ!
	TargetVolumeName string
	ArchiveTar       string
	HelperImage      string
	Timeout          time.Duration
}

type VolumeRebuildResult struct {
	TargetVolume string `json:"targetVolume"`
	Verified     bool   `json:"verified"`
	FileCount    int    `json:"fileCount"`
	Note         string `json:"note"`
}

// ExportDockerVolume exports a Docker named volume read-only into a standalone tar file.
func ExportDockerVolume(ctx context.Context, spec VolumeExportSpec) error {
	if err := validateVolumeName(spec.VolumeName); err != nil {
		return err
	}
	if strings.TrimSpace(spec.OutputTar) == "" {
		return errors.New("outputTar is required")
	}
	helper := firstNonEmpty(spec.HelperImage, "alpine:3.20")
	absOut, err := filepath.Abs(spec.OutputTar)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(absOut), 0o750); err != nil {
		return err
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{
		"run", "--rm",
		"-v", spec.VolumeName + ":/src:ro",
		"-v", filepath.Dir(absOut) + ":/out",
		helper,
		"tar", "-cf", "/out/" + filepath.Base(absOut), "-C", "/src", ".",
	}
	cmd := exec.CommandContext(runCtx, "docker", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker volume export failed: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// RebuildDockerVolumeToNewName creates a brand-new Docker named volume and extracts the archive
// into it without ever overwriting an existing production volume.
func RebuildDockerVolumeToNewName(ctx context.Context, spec VolumeRebuildSpec) (*VolumeRebuildResult, error) {
	if err := validateVolumeName(spec.TargetVolumeName); err != nil {
		return nil, err
	}
	if spec.SourceVolumeName != "" && spec.SourceVolumeName == spec.TargetVolumeName {
		return nil, ErrVolumeOverwriteDenied
	}
	absTar, err := filepath.Abs(spec.ArchiveTar)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(absTar); err != nil {
		return nil, fmt.Errorf("archive tar not found: %w", err)
	}
	helper := firstNonEmpty(spec.HelperImage, "alpine:3.20")
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Check if target volume already exists -> refuse to overwrite live data!
	inspectCmd := exec.CommandContext(runCtx, "docker", "volume", "inspect", spec.TargetVolumeName)
	if err := inspectCmd.Run(); err == nil {
		return nil, fmt.Errorf("%w: volume %q already exists", ErrVolumeOverwriteDenied, spec.TargetVolumeName)
	}

	if out, err := exec.CommandContext(runCtx, "docker", "volume", "create", spec.TargetVolumeName).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("docker volume create failed: %v: %s", err, strings.TrimSpace(string(out)))
	}

	extractArgs := []string{
		"run", "--rm",
		"-v", spec.TargetVolumeName + ":/dst",
		"-v", filepath.Dir(absTar) + ":/in:ro",
		helper,
		"tar", "-xf", "/in/" + filepath.Base(absTar), "-C", "/dst",
	}
	if out, err := exec.CommandContext(runCtx, "docker", extractArgs...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("docker volume extract failed: %v: %s", err, strings.TrimSpace(string(out)))
	}

	// Verify restored volume file count read-only before administrator switches production container
	verifyArgs := []string{
		"run", "--rm",
		"-v", spec.TargetVolumeName + ":/dst:ro",
		helper,
		"sh", "-c", "find /dst -mindepth 1 | wc -l",
	}
	out, err := exec.CommandContext(runCtx, "docker", verifyArgs...).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("docker volume verify failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	var count int
	_, _ = fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &count)

	return &VolumeRebuildResult{
		TargetVolume: spec.TargetVolumeName,
		Verified:     true,
		FileCount:    count,
		Note:         "新命名卷已隔离重建并验证，请经应用核验后再手动切换生产容器挂载。",
	}, nil
}

func validateVolumeName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("docker volume name is required")
	}
	for _, r := range name {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-'
		if !ok {
			return fmt.Errorf("invalid docker volume name %q", name)
		}
	}
	return nil
}

// --- Raw File Sync (Rclone / Rsync) with Copy Default, Mirror Preview & Snapshot Repo Guard ---

type RawSyncSpec struct {
	Engine          string `json:"engine"` // rclone | rsync
	SourcePath      string `json:"sourcePath"`
	TargetPath      string `json:"targetPath"`
	Mode            string `json:"mode"` // copy (default) | mirror
	CryptEnabled    bool   `json:"cryptEnabled"`
	ConfirmedDigest string `json:"confirmedDigest,omitempty"`
}

type RawSyncPreview struct {
	Engine       string   `json:"engine"`
	Mode         string   `json:"mode"`
	CryptEnabled bool     `json:"cryptEnabled"`
	SourcePath   string   `json:"sourcePath"`
	TargetPath   string   `json:"targetPath"`
	ToCopy       []string `json:"toCopy"`
	ToUpdate     []string `json:"toUpdate"`
	ToDelete     []string `json:"toDelete"`
	Digest       string   `json:"digest"`
	GeneratedAt  int64    `json:"generatedAt"`
}

type RawSyncResult struct {
	Engine           string   `json:"engine"`
	Mode             string   `json:"mode"`
	CryptEnabled     bool     `json:"cryptEnabled"`
	CopiedCount      int      `json:"copiedCount"`
	UpdatedCount     int      `json:"updatedCount"`
	DeletedCount     int      `json:"deletedCount"`
	UsedExternalTool bool     `json:"usedExternalTool"`
	ToolCommand      []string `json:"toolCommand,omitempty"`
	VersionedReplica bool     `json:"versionedReplica"` // Always false: raw file sync is NOT a versioned snapshot replica
	ExecutedAt       int64    `json:"executedAt"`
}

// AssertNotSnapshotRepoPath guarantees that a Restic snapshot repository is NEVER mistaken
// for a business raw-file directory in rclone/rsync sync operations.
func AssertNotSnapshotRepoPath(ctx context.Context, db *store.DB, candidatePath string) error {
	cleanCand, err := filepath.Abs(candidatePath)
	if err != nil {
		cleanCand = filepath.Clean(candidatePath)
	}
	cleanCand = filepath.Clean(cleanCand)

	// 1. Check on-disk Restic repository fingerprint (config + data/ + snapshots/ + keys/)
	if looksLikeResticRepoDir(cleanCand) {
		return fmt.Errorf("%w: %s matches Restic snapshot repository layout", ErrSnapshotRepoForbidden, cleanCand)
	}

	// 2. Check all registered repositories in DB (exact match, subdirectory, or parent containment)
	if db != nil {
		rows, err := db.SQL.QueryContext(ctx, `SELECT locator, physical_key FROM repositories WHERE detached_at IS NULL`)
		if err == nil {
			var repoPaths []string
			for rows.Next() {
				var loc, pkey string
				if rows.Scan(&loc, &pkey) == nil {
					repoPaths = append(repoPaths, loc)
					if strings.HasPrefix(pkey, "local:") {
						repoPaths = append(repoPaths, strings.TrimPrefix(pkey, "local:"))
					}
				}
			}
			_ = rows.Close()
			for _, rp := range repoPaths {
				rp = strings.TrimSpace(rp)
				if rp == "" || strings.Contains(rp, "://") {
					continue
				}
				absRP, err := filepath.Abs(rp)
				if err != nil {
					continue
				}
				absRP = filepath.Clean(absRP)
				if pathsOverlap(cleanCand, absRP) {
					return fmt.Errorf("%w: %s overlaps registered snapshot repository %s", ErrSnapshotRepoForbidden, cleanCand, absRP)
				}
			}
		}
	}
	return nil
}

func looksLikeResticRepoDir(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "config")); err != nil {
		return false
	}
	markers := []string{"data", "snapshots", "keys"}
	matched := 0
	for _, m := range markers {
		if st, err := os.Stat(filepath.Join(dir, m)); err == nil && st.IsDir() {
			matched++
		}
	}
	return matched >= 2
}

func pathsOverlap(a, b string) bool {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if a == b {
		return true
	}
	sep := string(os.PathSeparator)
	return strings.HasPrefix(a, b+sep) || strings.HasPrefix(b, a+sep)
}

// PreviewRawFileSync computes an exact diff (toCopy, toUpdate, toDelete) and deterministic SHA-256 digest
// between source and target directories. In copy mode toDelete is always empty.
func PreviewRawFileSync(ctx context.Context, db *store.DB, spec RawSyncSpec) (*RawSyncPreview, error) {
	if spec.Engine != SyncEngineRclone && spec.Engine != SyncEngineRsync {
		return nil, fmt.Errorf("unsupported sync engine %q (must be rclone or rsync)", spec.Engine)
	}
	if spec.Mode == "" {
		spec.Mode = SyncModeCopy
	}
	if spec.Mode != SyncModeCopy && spec.Mode != SyncModeMirror {
		return nil, fmt.Errorf("unsupported sync mode %q", spec.Mode)
	}
	if err := AssertNotSnapshotRepoPath(ctx, db, spec.SourcePath); err != nil {
		return nil, err
	}
	if err := AssertNotSnapshotRepoPath(ctx, db, spec.TargetPath); err != nil {
		return nil, err
	}

	srcFiles, err := mapTreeHashes(spec.SourcePath)
	if err != nil {
		return nil, fmt.Errorf("scan source: %w", err)
	}
	dstFiles, err := mapTreeHashes(spec.TargetPath)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("scan target: %w", err)
	}
	if dstFiles == nil {
		dstFiles = map[string]string{}
	}

	var toCopy, toUpdate, toDelete []string
	for rel, sHash := range srcFiles {
		dHash, exists := dstFiles[rel]
		if !exists {
			toCopy = append(toCopy, rel)
		} else if dHash != sHash {
			toUpdate = append(toUpdate, rel)
		}
	}
	if spec.Mode == SyncModeMirror {
		for rel := range dstFiles {
			if _, exists := srcFiles[rel]; !exists {
				toDelete = append(toDelete, rel)
			}
		}
	}
	sort.Strings(toCopy)
	sort.Strings(toUpdate)
	sort.Strings(toDelete)

	if toCopy == nil {
		toCopy = []string{}
	}
	if toUpdate == nil {
		toUpdate = []string{}
	}
	if toDelete == nil {
		toDelete = []string{}
	}

	digestPayload, _ := json.Marshal(struct {
		Engine       string   `json:"engine"`
		Mode         string   `json:"mode"`
		CryptEnabled bool     `json:"cryptEnabled"`
		SourcePath   string   `json:"sourcePath"`
		TargetPath   string   `json:"targetPath"`
		ToCopy       []string `json:"toCopy"`
		ToUpdate     []string `json:"toUpdate"`
		ToDelete     []string `json:"toDelete"`
	}{
		Engine:       spec.Engine,
		Mode:         spec.Mode,
		CryptEnabled: spec.CryptEnabled,
		SourcePath:   filepath.Clean(spec.SourcePath),
		TargetPath:   filepath.Clean(spec.TargetPath),
		ToCopy:       toCopy,
		ToUpdate:     toUpdate,
		ToDelete:     toDelete,
	})
	sum := sha256.Sum256(digestPayload)

	return &RawSyncPreview{
		Engine:       spec.Engine,
		Mode:         spec.Mode,
		CryptEnabled: spec.CryptEnabled,
		SourcePath:   spec.SourcePath,
		TargetPath:   spec.TargetPath,
		ToCopy:       toCopy,
		ToUpdate:     toUpdate,
		ToDelete:     toDelete,
		Digest:       hex.EncodeToString(sum[:]),
		GeneratedAt:  store.NowMillis(),
	}, nil
}

// ExecuteRawFileSync executes raw file replication.
// - Default mode "copy" NEVER deletes target files.
// - Mode "mirror" MUST carry a ConfirmedDigest matching a fresh live PreviewRawFileSync digest!
// - Snapshot repository paths are strictly rejected.
func ExecuteRawFileSync(ctx context.Context, db *store.DB, spec RawSyncSpec) (*RawSyncResult, error) {
	if spec.Mode == "" {
		spec.Mode = SyncModeCopy
	}
	livePreview, err := PreviewRawFileSync(ctx, db, spec)
	if err != nil {
		return nil, err
	}
	if spec.Mode == SyncModeMirror {
		if strings.TrimSpace(spec.ConfirmedDigest) == "" {
			return nil, ErrMirrorPreviewRequired
		}
		if spec.ConfirmedDigest != livePreview.Digest {
			return nil, fmt.Errorf("%w: confirmed=%s live=%s", ErrMirrorPreviewStale, spec.ConfirmedDigest, livePreview.Digest)
		}
	}

	if err := os.MkdirAll(spec.TargetPath, 0o750); err != nil {
		return nil, err
	}

	usedTool := false
	var toolCmd []string

	// Use native rclone or rsync binary via strict argument array when installed on the host
	if spec.Engine == SyncEngineRsync {
		if bin, lookErr := exec.LookPath("rsync"); lookErr == nil {
			args := []string{"-a"}
			if spec.Mode == SyncModeMirror {
				args = append(args, "--delete")
			}
			srcArg := strings.TrimRight(spec.SourcePath, string(os.PathSeparator)) + string(os.PathSeparator)
			dstArg := strings.TrimRight(spec.TargetPath, string(os.PathSeparator)) + string(os.PathSeparator)
			args = append(args, srcArg, dstArg)
			cmd := exec.CommandContext(ctx, bin, args...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				return nil, fmt.Errorf("rsync execution failed: %v: %s", err, strings.TrimSpace(stderr.String()))
			}
			usedTool = true
			toolCmd = append([]string{bin}, args...)
		}
	} else if spec.Engine == SyncEngineRclone {
		if bin, lookErr := exec.LookPath("rclone"); lookErr == nil && !spec.CryptEnabled {
			sub := "copy"
			if spec.Mode == SyncModeMirror {
				sub = "sync"
			}
			args := []string{sub, spec.SourcePath, spec.TargetPath}
			cmd := exec.CommandContext(ctx, bin, args...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				return nil, fmt.Errorf("rclone execution failed: %v: %s", err, strings.TrimSpace(stderr.String()))
			}
			usedTool = true
			toolCmd = append([]string{bin}, args...)
		}
	}

	// Deterministic built-in local sync fallback if external tool is not installed in the host environment
	if !usedTool {
		for _, rel := range append(append([]string{}, livePreview.ToCopy...), livePreview.ToUpdate...) {
			if err := copySingleFile(
				filepath.Join(spec.SourcePath, filepath.FromSlash(rel)),
				filepath.Join(spec.TargetPath, filepath.FromSlash(rel)),
			); err != nil {
				return nil, err
			}
		}
		if spec.Mode == SyncModeMirror {
			for _, rel := range livePreview.ToDelete {
				_ = os.Remove(filepath.Join(spec.TargetPath, filepath.FromSlash(rel)))
			}
		}
	}

	return &RawSyncResult{
		Engine:           spec.Engine,
		Mode:             spec.Mode,
		CryptEnabled:     spec.CryptEnabled,
		CopiedCount:      len(livePreview.ToCopy),
		UpdatedCount:     len(livePreview.ToUpdate),
		DeletedCount:     len(livePreview.ToDelete),
		UsedExternalTool: usedTool,
		ToolCommand:      toolCmd,
		VersionedReplica: false,
		ExecutedAt:       store.NowMillis(),
	}, nil
}

func mapTreeHashes(root string) (map[string]string, error) {
	st, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", root)
	}
	res := make(map[string]string)
	err = filepath.Walk(root, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		h, err := computeFileSHA256(p)
		if err != nil {
			return err
		}
		res[filepath.ToSlash(rel)] = h
		return nil
	})
	return res, err
}

func copySingleFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
