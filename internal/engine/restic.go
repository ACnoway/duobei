package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
)

type Progress struct {
	Stage          string  `json:"stage"`
	PercentDone    float64 `json:"percentDone,omitempty"`
	ProcessedBytes int64   `json:"processedBytes,omitempty"`
	TotalBytes     int64   `json:"totalBytes,omitempty"`
	FilesDone      int64   `json:"filesDone,omitempty"`
	Message        string  `json:"message,omitempty"`
}

type ResticConfig struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
}

type Snapshot struct {
	ID       string   `json:"id"`
	ShortID  string   `json:"short_id"`
	Original string   `json:"original,omitempty"`
	Time     string   `json:"time"`
	Hostname string   `json:"hostname"`
	Paths    []string `json:"paths"`
	Tags     []string `json:"tags"`
	Username string   `json:"username"`
}

var (
	errSnapshotListTimeout = errors.New("[timeout] restic snapshots timed out")
	errRepositoryLocked    = errors.New("[repo_locked] repository is locked by another operation")
	ErrInvalidSnapshotID   = errors.New("snapshot ID must be 8 to 64 hexadecimal characters")
	snapshotIDPattern      = regexp.MustCompile(`^[0-9a-fA-F]{8,64}$`)
)

// ValidateSnapshotID accepts only explicit Restic IDs or their hexadecimal prefixes.
func ValidateSnapshotID(id string) error {
	if !snapshotIDPattern.MatchString(id) {
		return ErrInvalidSnapshotID
	}
	return nil
}

type BackupSpec struct {
	RepoPath    string
	Password    string
	CacheDir    string
	WorkDir     string
	Paths       []string
	Excludes    []string
	Tags        []string
	SQLitePaths []string
	Timeout     time.Duration
}

type BackupResult struct {
	Outcome        string   `json:"outcome"` // succeeded, incomplete, failed
	Complete       bool     `json:"complete"`
	ExitCode       int      `json:"exitCode"`
	SnapshotID     string   `json:"snapshotId,omitempty"`
	FilesNew       int64    `json:"filesNew,omitempty"`
	FilesChanged   int64    `json:"filesChanged,omitempty"`
	DataAddedBytes int64    `json:"dataAddedBytes,omitempty"`
	TotalBytes     int64    `json:"totalBytes,omitempty"`
	RetryClass     string   `json:"retryClass,omitempty"`
	SafeMessage    string   `json:"safeMessage,omitempty"`
	StagedSQLite   []string `json:"stagedSqlite,omitempty"`
}

type RestoreSpec struct {
	RepoPath   string
	Password   string
	CacheDir   string
	SnapshotID string
	TargetDir  string
	ReadOnly   bool
	Timeout    time.Duration
}

type RestoreResult struct {
	Outcome       string `json:"outcome"`
	ExitCode      int    `json:"exitCode"`
	TargetDir     string `json:"targetDir"`
	SnapshotID    string `json:"snapshotId"`
	RestoredFiles int64  `json:"restoredFiles,omitempty"`
	RestoredBytes int64  `json:"restoredBytes,omitempty"`
	RetryClass    string `json:"retryClass,omitempty"`
	SafeMessage   string `json:"safeMessage,omitempty"`
}

type ResticEngine struct {
	Binary      string
	RcloneRoots []string
	Rclone      *RcloneInstaller
	Cloud       *CloudRegistry
	// Set by the control plane; standalone engines have their own local policy.
	CheckLocalRepo func(string) error
}

func NewResticEngine() *ResticEngine {
	return &ResticEngine{Binary: "restic"}
}

func (r *ResticEngine) bin() string {
	if r.Binary != "" {
		return r.Binary
	}
	return "restic"
}

// ProbeReadOnly inspects an existing Restic repository without ever writing or creating lock files.
func (r *ResticEngine) ProbeReadOnly(ctx context.Context, repoPath, password, cacheDir string) (*ResticConfig, error) {
	if !IsRclone(repoPath) {
		info, err := os.Stat(repoPath)
		if err != nil {
			return nil, fmt.Errorf("repository path inaccessible: %w", err)
		}
		if !info.IsDir() {
			return nil, errors.New("repository path is not a directory")
		}
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, fmt.Errorf("prepare external cache dir: %w", err)
	}

	args := []string{"--no-lock", "--cache-dir", cacheDir, "cat", "--", "config"}
	stdout, stderr, code, runErr := r.runCaptured(ctx, repoPath, password, args, 30*time.Second)
	if runErr != nil || code != 0 {
		class, msg := classifyResticError(code, stderr, stdout, password)
		return nil, fmt.Errorf("[%s] %s", class, msg)
	}
	var cfg ResticConfig
	if err := json.Unmarshal(stdout, &cfg); err != nil {
		return nil, fmt.Errorf("parse restic config: %w", err)
	}
	if cfg.ID == "" {
		return nil, errors.New("restic config missing repository id")
	}
	return &cfg, nil
}

// InitManaged initializes a brand-new Restic repository after verifying target directory is empty.
func (r *ResticEngine) InitManaged(ctx context.Context, repoPath, password, cacheDir string) (*ResticConfig, error) {
	if IsRclone(repoPath) {
		if err := r.CheckRemote(repoPath); err != nil {
			return nil, err
		}
		if err := r.checkRemoteEmpty(ctx, repoPath); err != nil {
			return nil, err
		}
	} else {
		if r.CheckLocalRepo != nil {
			if err := r.CheckLocalRepo(repoPath); err != nil {
				return nil, err
			}
		}
		if err := agent.CheckEmptyDir(repoPath); err != nil {
			return nil, fmt.Errorf("new repository target must be empty: %w", err)
		}
		if err := os.MkdirAll(repoPath, 0o750); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, err
	}
	stdout, stderr, code, runErr := r.runCaptured(ctx, repoPath, password, []string{"--cache-dir", cacheDir, "init"}, 60*time.Second)
	if runErr != nil || code != 0 {
		class, msg := classifyResticError(code, stderr, stdout, password)
		return nil, fmt.Errorf("[%s] %s", class, msg)
	}
	return r.ProbeReadOnly(ctx, repoPath, password, cacheDir)
}

// ListSnapshots lists snapshots from a repository. Uses --no-lock when readOnly is true.
func (r *ResticEngine) ListSnapshots(ctx context.Context, repoPath, password, cacheDir string, readOnly bool) ([]Snapshot, error) {
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, err
	}
	args := make([]string, 0, 8)
	if readOnly {
		args = append(args, "--no-lock")
	}
	args = append(args, "--cache-dir", cacheDir, "snapshots", "--json")

	stdout, stderr, code, runErr := r.runCaptured(ctx, repoPath, password, args, 60*time.Second)
	if runErr != nil || code != 0 {
		class, msg := classifyResticError(code, stderr, stdout, password)
		if class == "repo_locked" {
			return nil, errRepositoryLocked
		}
		if class == "tool_error" && errors.Is(runErr, context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, errSnapshotListTimeout
		}
		return nil, fmt.Errorf("[%s] %s", class, msg)
	}
	trimmed := bytes.TrimSpace(stdout)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return []Snapshot{}, nil
	}
	var snaps []Snapshot
	if err := json.Unmarshal(trimmed, &snaps); err != nil {
		return nil, fmt.Errorf("parse snapshots json: %w", err)
	}
	return snaps, nil
}

// Backup runs restic backup with argument arrays, optional SQLite online export staging, and strict exit-code handling.
func (r *ResticEngine) Backup(ctx context.Context, spec BackupSpec, emit func(Progress)) (*BackupResult, error) {
	if err := r.CheckRemote(spec.RepoPath); err != nil {
		return nil, err
	}
	if len(spec.Paths) == 0 {
		return nil, errors.New("at least one backup source path is required")
	}
	if err := os.MkdirAll(spec.CacheDir, 0o700); err != nil {
		return nil, err
	}

	backupPaths := append([]string(nil), spec.Paths...)
	excludes := append([]string(nil), spec.Excludes...)
	var stagedCleanups []func()
	var stagedList []string

	defer func() {
		for _, fn := range stagedCleanups {
			fn()
		}
	}()

	// Export live SQLite databases via SQLite Online Backup API (VACUUM INTO) + integrity check.
	if len(spec.SQLitePaths) > 0 {
		stageRoot, err := os.MkdirTemp(spec.WorkDir, "duobei-sqlite-*")
		if err != nil {
			return nil, fmt.Errorf("create sqlite stage dir: %w", err)
		}
		stagedCleanups = append(stagedCleanups, func() { _ = os.RemoveAll(stageRoot) })

		if emit != nil {
			emit(Progress{Stage: "sqlite_export", Message: fmt.Sprintf("exporting %d SQLite database(s) online", len(spec.SQLitePaths))})
		}
		exported, dbExcludes, err := StageSQLiteDatabases(ctx, spec.SQLitePaths, spec.Paths, stageRoot)
		if err != nil {
			return &BackupResult{
				Outcome:     "failed",
				Complete:    false,
				ExitCode:    -1,
				RetryClass:  "sqlite_export_failed",
				SafeMessage: Redact(err.Error(), []string{spec.Password}),
			}, err
		}
		excludes = append(excludes, dbExcludes...)
		stagedList = exported
		// Backup from the staged directory alongside source paths; relative mapping is preserved under _duobei_sqlite or original relpath.
		backupPaths = append(backupPaths, stageRoot)
	}

	args := []string{"--cache-dir", spec.CacheDir, "backup", "--json"}
	for _, tag := range spec.Tags {
		if strings.TrimSpace(tag) != "" {
			args = append(args, "--tag", tag)
		}
	}
	for _, ex := range excludes {
		if strings.TrimSpace(ex) != "" {
			args = append(args, "--exclude", ex)
		}
	}
	args = append(args, "--")
	args = append(args, backupPaths...)

	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, r.bin(), args...)
	setupProcessGroup(cmd)
	cmd.Env = resticEnv(spec.RepoPath, spec.Password, spec.CacheDir)
	if err := r.configureCloud(runCtx, cmd, spec.RepoPath); err != nil {
		return nil, err
	}

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start restic: %w", err)
	}

	doneCh := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			killProcessGroup(cmd)
		case <-doneCh:
		}
	}()

	var (
		snapshotID     string
		filesNew       int64
		filesChanged   int64
		dataAdded      int64
		totalBytes     int64
		stderrBuf      bytes.Buffer
		lastStderrLine string
		lastErrorLine  string
	)

	errReadDone := make(chan struct{})
	go func() {
		defer close(errReadDone)
		if IsRclone(spec.RepoPath) {
			// A provider error may contain a signed URL or account details.
			_, _ = io.Copy(io.Discard, stderrPipe)
			return
		}
		scanner := bufio.NewScanner(io.LimitReader(stderrPipe, 1<<20))
		scanner.Buffer(make([]byte, 4096), 64*1024)
		for scanner.Scan() {
			line := Redact(scanner.Text(), []string{spec.Password})
			stderrBuf.WriteString(line)
			stderrBuf.WriteByte('\n')
			lastStderrLine = line
			if emit != nil {
				emit(Progress{Stage: "backup_stderr", Message: line})
			}
		}
	}()

	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 8192), 256*1024)
	for scanner.Scan() {
		rawLine := scanner.Bytes()
		var msg map[string]any
		if err := json.Unmarshal(rawLine, &msg); err != nil {
			continue
		}
		mt, _ := msg["message_type"].(string)
		switch mt {
		case "status":
			if emit != nil {
				p := Progress{Stage: "backup"}
				if v, ok := msg["percent_done"].(float64); ok {
					p.PercentDone = v
				}
				if v, ok := msg["bytes_done"].(float64); ok {
					p.ProcessedBytes = int64(v)
				}
				if v, ok := msg["total_bytes"].(float64); ok {
					p.TotalBytes = int64(v)
				}
				if v, ok := msg["files_done"].(float64); ok {
					p.FilesDone = int64(v)
				}
				emit(p)
			}
		case "summary":
			if v, ok := msg["snapshot_id"].(string); ok {
				snapshotID = v
			}
			if v, ok := msg["files_new"].(float64); ok {
				filesNew = int64(v)
			}
			if v, ok := msg["files_changed"].(float64); ok {
				filesChanged = int64(v)
			}
			if v, ok := msg["data_added"].(float64); ok {
				dataAdded = int64(v)
			}
			if v, ok := msg["total_bytes_processed"].(float64); ok {
				totalBytes = int64(v)
			}
		case "error":
			if IsRclone(spec.RepoPath) {
				continue
			}
			if errObj, ok := msg["error"].(map[string]any); ok {
				if m, ok := errObj["message"].(string); ok {
					lastErrorLine = Redact(m, []string{spec.Password})
				}
			}
		}
	}

	<-errReadDone
	// Prefer the structured error; stderr is only read here after its writer finishes.
	if lastErrorLine == "" {
		lastErrorLine = lastStderrLine
	}
	waitErr := cmd.Wait()
	close(doneCh)

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	res := &BackupResult{
		ExitCode:       exitCode,
		SnapshotID:     snapshotID,
		FilesNew:       filesNew,
		FilesChanged:   filesChanged,
		DataAddedBytes: dataAdded,
		TotalBytes:     totalBytes,
		StagedSQLite:   stagedList,
	}

	if runCtx.Err() != nil {
		res.Outcome = "failed"
		res.Complete = false
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			res.RetryClass = "timeout"
			res.SafeMessage = "backup timed out and process group was terminated"
		} else {
			res.RetryClass = "cancelled"
			res.SafeMessage = "backup cancelled"
		}
		return res, runCtx.Err()
	}

	switch exitCode {
	case 0:
		if snapshotID == "" {
			res.Outcome = "failed"
			res.Complete = false
			res.RetryClass = "missing_snapshot_id"
			res.SafeMessage = "restic exited 0 without returning a snapshot ID"
			return res, errors.New(res.SafeMessage)
		}
		res.Outcome = "succeeded"
		res.Complete = true
		res.SafeMessage = fmt.Sprintf("snapshot %s created", snapshotID)
		return res, nil
	case 3:
		// Restic exit code 3: some source files could not be read; snapshot is INCOMPLETE.
		res.Outcome = "incomplete"
		res.Complete = false
		res.RetryClass = "source_unreadable"
		res.SafeMessage = "incomplete snapshot: some source files could not be read"
		if lastErrorLine != "" {
			res.SafeMessage += " (" + lastErrorLine + ")"
		}
		return res, errors.New(res.SafeMessage)
	default:
		class, msg := classifyResticError(exitCode, stderrBuf.Bytes(), []byte(lastErrorLine), spec.Password)
		res.Outcome = "failed"
		res.Complete = false
		res.RetryClass = class
		res.SafeMessage = msg
		return res, errors.New(msg)
	}
}

// Restore extracts a specific snapshot ID into an empty target directory. Uses --no-lock when readOnly is true.
func (r *ResticEngine) Restore(ctx context.Context, spec RestoreSpec, emit func(Progress)) (*RestoreResult, error) {
	if err := ValidateSnapshotID(spec.SnapshotID); err != nil {
		return nil, err
	}
	if err := agent.CheckEmptyDir(spec.TargetDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(spec.TargetDir, 0o750); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(spec.CacheDir, 0o700); err != nil {
		return nil, err
	}

	args := make([]string, 0, 10)
	if spec.ReadOnly {
		args = append(args, "--no-lock")
	}
	args = append(args, "--cache-dir", spec.CacheDir, "restore", "--target", spec.TargetDir, "--json", "--", spec.SnapshotID)

	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	stdout, stderr, code, runErr := r.runCaptured(ctx, spec.RepoPath, spec.Password, args, timeout)
	res := &RestoreResult{
		ExitCode:   code,
		TargetDir:  spec.TargetDir,
		SnapshotID: spec.SnapshotID,
	}
	if runErr != nil || code != 0 {
		class, msg := classifyResticError(code, stderr, stdout, spec.Password)
		res.Outcome = "failed"
		res.RetryClass = class
		res.SafeMessage = msg
		return res, errors.New(msg)
	}

	// Parse restore summary line if present.
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		var msg map[string]any
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		if msg["message_type"] == "summary" {
			if v, ok := msg["files_restored"].(float64); ok {
				res.RestoredFiles = int64(v)
			}
			if v, ok := msg["bytes_restored"].(float64); ok {
				res.RestoredBytes = int64(v)
			}
		}
	}
	res.Outcome = "succeeded"
	res.SafeMessage = fmt.Sprintf("restored snapshot %s to %s", spec.SnapshotID, spec.TargetDir)
	if emit != nil {
		emit(Progress{Stage: "restore", Message: res.SafeMessage, ProcessedBytes: res.RestoredBytes, FilesDone: res.RestoredFiles})
	}
	return res, nil
}

func (r *ResticEngine) runCaptured(ctx context.Context, repoPath, password string, args []string, timeout time.Duration) ([]byte, []byte, int, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, r.bin(), args...)
	setupProcessGroup(cmd)
	if err := r.CheckRemote(repoPath); err != nil {
		return nil, nil, -1, err
	}
	cmd.Env = resticEnv(repoPath, password, "")
	if err := r.configureCloud(runCtx, cmd, repoPath); err != nil {
		return nil, nil, -1, err
	}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, nil, -1, err
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			killProcessGroup(cmd)
		case <-done:
		}
	}()
	err := cmd.Wait()
	close(done)

	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}
	if err != nil && runCtx.Err() != nil {
		err = runCtx.Err()
	}
	if err != nil && IsRclone(repoPath) {
		class, msg := classifyResticError(code, stderr.Bytes(), stdout.Bytes(), password)
		if class == "tool_error" {
			msg = "网盘访问失败，请核对 Rclone 授权、路径和仓库密码"
		}
		return nil, []byte(msg), code, err
	}
	return stdout.Bytes(), stderr.Bytes(), code, err
}

func resticEnv(repoPath, password, cacheDir string) []string {
	env := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "RESTIC_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"RESTIC_REPOSITORY="+repoPath,
		"RESTIC_PASSWORD="+password,
	)
	if cacheDir != "" {
		env = append(env, "RESTIC_CACHE_DIR="+cacheDir)
	}
	return env
}

func classifyResticError(exitCode int, stderr, stdout []byte, password string) (string, string) {
	combined := strings.TrimSpace(string(stderr))
	if combined == "" {
		combined = strings.TrimSpace(string(stdout))
	}
	safe := Redact(combined, []string{password})
	lower := strings.ToLower(safe)

	switch {
	case strings.Contains(lower, "wrong password") || strings.Contains(lower, "no key found"):
		return "wrong_password", "repository password is incorrect"
	case strings.Contains(lower, "is there a repository") || strings.Contains(lower, "repository does not exist") || exitCode == 10:
		return "repo_not_found", "repository does not exist at target path"
	case strings.Contains(lower, "no space left on device") || strings.Contains(lower, "disk full"):
		return "disk_full", "target storage has no space left"
	case strings.Contains(lower, "permission denied"):
		return "permission_denied", "permission denied while accessing path or repository"
	case exitCode == 11 || strings.Contains(lower, "repository is already locked"):
		return "repo_locked", "repository is locked by another operation"
	case strings.Contains(lower, "unable to create lock"):
		return "lock_failed", "could not create repository lock"
	case exitCode == 3:
		return "source_unreadable", "incomplete snapshot: some source files could not be read"
	default:
		if safe == "" {
			safe = fmt.Sprintf("restic exited with code %d", exitCode)
		}
		if len(safe) > 400 {
			safe = safe[:400] + "..."
		}
		return "tool_error", safe
	}
}

// PhysicalKey computes a normalized physical identifier for a repository locator.
func PhysicalKey(endpointID, locator string) (string, error) {
	if IsRclone(locator) {
		return locator, nil
	}
	canon, err := agent.CanonicalPath(locator)
	if err != nil {
		return "", err
	}
	return "local:" + filepath.Clean(canon), nil
}
