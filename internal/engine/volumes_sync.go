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
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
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
	ErrSyncCryptUnsupported  = errors.New("encrypted raw file sync is not supported; refusing plaintext transfer")
)

// --- Docker Named Volume Export & Safe Rebuild ---

type VolumeExportSpec struct {
	VolumeName     string
	OutputTar      string
	AllowedRoots   []string `json:"-"`
	ProtectedPaths []string `json:"-"`
	Timeout        time.Duration
}

type VolumeRebuildSpec struct {
	SourceVolumeName string // optional; if set, TargetVolumeName must differ!
	TargetVolumeName string
	ArchiveTar       string
	AllowedRoots     []string `json:"-"`
	ProtectedPaths   []string `json:"-"`
	Timeout          time.Duration
}

type VolumeRebuildResult struct {
	TargetVolume string `json:"targetVolume"`
	Verified     bool   `json:"verified"`
	FileCount    int    `json:"fileCount"`
	Note         string `json:"note"`
}

var (
	volumeNamePattern   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	volumeDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func validateVolumeName(name string) error {
	if !volumeNamePattern.MatchString(name) {
		return errors.New("invalid docker volume name")
	}
	return nil
}

func volumeHelperImage() (string, error) {
	digest := os.Getenv("DUOBEI_DOCKER_HELPER_DIGEST")
	if !volumeDigestPattern.MatchString(digest) {
		return "", errors.New("DUOBEI_DOCKER_HELPER_DIGEST must pin a trusted Alpine image by sha256 digest")
	}
	return "docker.io/library/alpine@" + digest, nil
}

// Only the named volume is mounted. Archive bytes travel over stdin/stdout,
// never via a bind mount of the archive's parent directory.
func volumeHelperArgs(image, name string, readOnly bool, command ...string) []string {
	mount := "type=volume,src=" + name + ",dst=/volume,volume-nocopy"
	args := []string{"run", "--rm", "--pull=never", "--network=none", "--read-only", "--security-opt=no-new-privileges"}
	if readOnly {
		mount += ",readonly"
	} else {
		args = append(args, "-i")
	}
	args = append(args, "--mount", mount, "--", image)
	return append(args, command...)
}

func validateTransferPath(path string, roots, protected []string) (string, error) {
	canon, err := agent.ValidateAllowedPath(path, roots)
	if err != nil {
		return "", err
	}
	if err := agent.CheckNoOverlap([]string{canon}, protected); err != nil {
		return "", err
	}
	return canon, nil
}

// ExportDockerVolume exports a Docker named volume read-only into a standalone tar file.
func ExportDockerVolume(ctx context.Context, spec VolumeExportSpec) error {
	if err := validateVolumeName(spec.VolumeName); err != nil {
		return err
	}
	absOut, err := validateTransferPath(spec.OutputTar, spec.AllowedRoots, spec.ProtectedPaths)
	if err != nil {
		return err
	}
	helper, err := volumeHelperImage()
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

	archive, err := os.OpenFile(absOut, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	args := volumeHelperArgs(helper, spec.VolumeName, true, "tar", "-cf", "-", "-C", "/volume", ".")
	cmd := exec.CommandContext(runCtx, "docker", args...)
	cmd.Stdout = archive
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := errors.Join(cmd.Run(), archive.Close()); err != nil {
		_ = os.Remove(absOut)
		return fmt.Errorf("docker volume export failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// RebuildDockerVolumeToNewName creates a brand-new Docker named volume and extracts the archive
// into it without ever overwriting an existing production volume.
func RebuildDockerVolumeToNewName(ctx context.Context, spec VolumeRebuildSpec) (*VolumeRebuildResult, error) {
	if err := validateVolumeName(spec.TargetVolumeName); err != nil {
		return nil, err
	}
	if spec.SourceVolumeName != "" {
		if err := validateVolumeName(spec.SourceVolumeName); err != nil {
			return nil, err
		}
		if spec.SourceVolumeName == spec.TargetVolumeName {
			return nil, ErrVolumeOverwriteDenied
		}
	}
	absTar, err := validateTransferPath(spec.ArchiveTar, spec.AllowedRoots, spec.ProtectedPaths)
	if err != nil {
		return nil, err
	}
	helper, err := volumeHelperImage()
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(absTar)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("archive tar must be a regular file")
	}
	archive, err := os.Open(absTar)
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	if opened, err := archive.Stat(); err != nil || !os.SameFile(info, opened) {
		return nil, errors.New("archive tar changed while opening")
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Check if target volume already exists -> refuse to overwrite live data!
	inspectCmd := exec.CommandContext(runCtx, "docker", "volume", "inspect", "--", spec.TargetVolumeName)
	if err := inspectCmd.Run(); err == nil {
		return nil, fmt.Errorf("%w: volume %q already exists", ErrVolumeOverwriteDenied, spec.TargetVolumeName)
	}

	// Docker create is idempotent for existing names. Require our fresh label
	// even when the initial inspect failed or another creator won the race.
	claim := store.NewID("rebuild")
	if out, err := exec.CommandContext(runCtx, "docker", "volume", "create", "--label", "duobei.rebuild="+claim, "--", spec.TargetVolumeName).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("docker volume create failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	label, err := exec.CommandContext(runCtx, "docker", "volume", "inspect", "--format", `{{index .Labels "duobei.rebuild"}}`, "--", spec.TargetVolumeName).Output()
	if err != nil || strings.TrimSpace(string(label)) != claim {
		return nil, ErrVolumeOverwriteDenied
	}

	extractArgs := volumeHelperArgs(helper, spec.TargetVolumeName, false, "tar", "-xf", "-", "-C", "/volume")
	extract := exec.CommandContext(runCtx, "docker", extractArgs...)
	extract.Stdin = archive
	if out, err := extract.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("docker volume extract failed: %v: %s", err, strings.TrimSpace(string(out)))
	}

	// Verify restored volume file count read-only before administrator switches production container
	verifyArgs := volumeHelperArgs(helper, spec.TargetVolumeName, true, "sh", "-o", "pipefail", "-c", `find /volume -mindepth 1 -print0 | tr -cd '\000' | wc -c`)
	out, err := exec.CommandContext(runCtx, "docker", verifyArgs...).Output()
	if err != nil {
		return nil, fmt.Errorf("docker volume verify failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	count, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || count < 0 {
		return nil, errors.New("invalid docker volume verification result")
	}

	return &VolumeRebuildResult{
		TargetVolume: spec.TargetVolumeName,
		Verified:     true,
		FileCount:    count,
		Note:         "新命名卷已隔离重建并验证，请经应用核验后再手动切换生产容器挂载。",
	}, nil
}

// --- Raw File Sync (Rclone / Rsync) with Copy Default, Mirror Preview & Snapshot Repo Guard ---

type RawSyncSpec struct {
	AllowedSources  []string `json:"-"`
	AllowedRestores []string `json:"-"`
	ProtectedPaths  []string `json:"-"`
	Engine          string   `json:"engine"` // rclone | rsync
	SourcePath      string   `json:"sourcePath"`
	TargetPath      string   `json:"targetPath"`
	Mode            string   `json:"mode"` // copy (default) | mirror
	CryptEnabled    bool     `json:"cryptEnabled"`
	ConfirmedDigest string   `json:"confirmedDigest,omitempty"`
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
	cleanCand, err := agent.CanonicalPath(candidatePath)
	if err != nil {
		return err
	}
	// Reject subdirectories of unregistered repositories too. Nested repos
	// below the candidate are checked by the tree scan before any transfer.
	for dir := cleanCand; ; dir = filepath.Dir(dir) {
		if looksLikeResticRepoDir(dir) {
			return fmt.Errorf("%w: %s matches Restic snapshot repository layout", ErrSnapshotRepoForbidden, dir)
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}

	if db == nil {
		return nil
	}
	rows, err := db.SQL.QueryContext(ctx, `SELECT locator, physical_key FROM repositories WHERE detached_at IS NULL`)
	if err != nil {
		return fmt.Errorf("check registered repositories: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var loc, key string
		if err := rows.Scan(&loc, &key); err != nil {
			return err
		}
		paths := []string{loc}
		if local, ok := strings.CutPrefix(key, "local:"); ok {
			paths = append(paths, local)
		}
		for _, path := range paths {
			if path == "" || (!filepath.IsAbs(path) && strings.Contains(path, "://")) {
				continue
			}
			repo, err := agent.CanonicalPath(path)
			if err != nil {
				return err
			}
			if agent.IsWithin(cleanCand, repo) || agent.IsWithin(repo, cleanCand) {
				return fmt.Errorf("%w: %s overlaps registered snapshot repository %s", ErrSnapshotRepoForbidden, cleanCand, repo)
			}
		}
	}
	return rows.Err()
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

// PreviewRawFileSync computes an exact diff (toCopy, toUpdate, toDelete) and deterministic SHA-256 digest
// between source and target directories. In copy mode toDelete is always empty.
func PreviewRawFileSync(ctx context.Context, db *store.DB, spec RawSyncSpec) (*RawSyncPreview, error) {
	if spec.CryptEnabled {
		return nil, ErrSyncCryptUnsupported
	}
	if spec.Engine != SyncEngineRclone && spec.Engine != SyncEngineRsync {
		return nil, fmt.Errorf("unsupported sync engine %q (must be rclone or rsync)", spec.Engine)
	}
	if spec.Mode == "" {
		spec.Mode = SyncModeCopy
	}
	if spec.Mode != SyncModeCopy && spec.Mode != SyncModeMirror {
		return nil, fmt.Errorf("unsupported sync mode %q", spec.Mode)
	}
	var err error
	spec.SourcePath, err = validateTransferPath(spec.SourcePath, spec.AllowedSources, spec.ProtectedPaths)
	if err != nil {
		return nil, err
	}
	spec.TargetPath, err = validateTransferPath(spec.TargetPath, spec.AllowedRestores, spec.ProtectedPaths)
	if err != nil {
		return nil, err
	}
	if err := agent.CheckNoOverlap([]string{spec.SourcePath}, []string{spec.TargetPath}); err != nil {
		return nil, err
	}
	if err := AssertNotSnapshotRepoPath(ctx, db, spec.SourcePath); err != nil {
		return nil, err
	}
	if err := AssertNotSnapshotRepoPath(ctx, db, spec.TargetPath); err != nil {
		return nil, err
	}

	srcFiles, err := mapTreeHashes(ctx, spec.SourcePath, false)
	if err != nil {
		return nil, fmt.Errorf("scan source: %w", err)
	}
	dstFiles, err := mapTreeHashes(ctx, spec.TargetPath, true)
	if err != nil {
		return nil, fmt.Errorf("scan target: %w", err)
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
		Engine       string            `json:"engine"`
		Mode         string            `json:"mode"`
		CryptEnabled bool              `json:"cryptEnabled"`
		SourcePath   string            `json:"sourcePath"`
		TargetPath   string            `json:"targetPath"`
		SourceHashes map[string]string `json:"sourceHashes"`
		TargetHashes map[string]string `json:"targetHashes"`
	}{
		Engine:       spec.Engine,
		Mode:         spec.Mode,
		CryptEnabled: spec.CryptEnabled,
		SourcePath:   filepath.Clean(spec.SourcePath),
		TargetPath:   filepath.Clean(spec.TargetPath),
		SourceHashes: srcFiles,
		TargetHashes: dstFiles,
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
	// Use the checked canonical paths, not the original aliases or relative
	// names (which external tools may interpret as remote specifications).
	spec.SourcePath, spec.TargetPath = livePreview.SourcePath, livePreview.TargetPath
	if spec.Mode == SyncModeMirror {
		if strings.TrimSpace(spec.ConfirmedDigest) == "" {
			return nil, ErrMirrorPreviewRequired
		}
		if spec.ConfirmedDigest != livePreview.Digest {
			return nil, fmt.Errorf("%w: confirmed=%s live=%s", ErrMirrorPreviewStale, spec.ConfirmedDigest, livePreview.Digest)
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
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
			args = append(args, "--", srcArg, dstArg)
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
		if bin, lookErr := exec.LookPath("rclone"); lookErr == nil {
			sub := "copy"
			if spec.Mode == SyncModeMirror {
				sub = "sync"
			}
			args := []string{sub, "--", spec.SourcePath, spec.TargetPath}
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
		src, err := os.OpenRoot(spec.SourcePath)
		if err != nil {
			return nil, err
		}
		defer src.Close()
		dst, err := os.OpenRoot(spec.TargetPath)
		if err != nil {
			return nil, err
		}
		defer dst.Close()
		for _, rel := range append(append([]string{}, livePreview.ToCopy...), livePreview.ToUpdate...) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := copySingleFile(src, dst, filepath.FromSlash(rel)); err != nil {
				return nil, err
			}
		}
		if spec.Mode == SyncModeMirror {
			for _, rel := range livePreview.ToDelete {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if err := dst.Remove(filepath.FromSlash(rel)); err != nil {
					return nil, err
				}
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

func mapTreeHashes(ctx context.Context, root string, allowMissing bool) (map[string]string, error) {
	st, err := os.Lstat(root)
	if allowMissing && os.IsNotExist(err) {
		return map[string]string{}, nil
	}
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
		if err := ctx.Err(); err != nil {
			return err
		}
		if info.IsDir() {
			if looksLikeResticRepoDir(p) {
				return fmt.Errorf("%w: nested repository %s", ErrSnapshotRepoForbidden, p)
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("raw sync refuses symlinks and special files: %s", p)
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

func copySingleFile(src, dst *os.Root, rel string) error {
	// Go 1.24's Root provides Mkdir but not MkdirAll. Keep creation and
	// opens confined to the checked trees, even if a subtree is replaced.
	dir := ""
	if parent := filepath.Dir(rel); parent != "." {
		for _, component := range strings.Split(parent, string(os.PathSeparator)) {
			dir = filepath.Join(dir, component)
			if err := dst.Mkdir(dir, 0o750); err != nil && !os.IsExist(err) {
				return err
			}
		}
	}
	in, err := src.Open(rel)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := dst.OpenFile(rel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
