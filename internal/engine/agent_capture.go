package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/protocol"
)

var (
	captureID          = regexp.MustCompile(`^[0-9a-f]{64}$`)
	errCapturePassword = errors.New("capture requires a private, regular, single-line <state-dir>/capture.password file (maximum 4096 bytes)")
)

type agentCapture struct {
	cfg     agent.Config
	profile protocol.CaptureProfile
	cache   string
}

// NewAgentCapture opts in to exactly one locally configured backup. Registration
// checks the local policy, but never opens a repository or retains its password.
func NewAgentCapture(cfg agent.Config) (agent.TaskExecutor, error) {
	if cfg.Capture == nil {
		return nil, nil
	}
	p := *cfg.Capture
	if !captureID.MatchString(p.NativeID) {
		return nil, errors.New("capture requires a full lowercase Restic repository ID")
	}
	if cfg.StateDir == "" {
		return nil, errors.New("capture requires an agent state directory")
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = filepath.Join(cfg.StateDir, "work")
	}
	if cfg.BinaryPath == "" {
		var err error
		if cfg.BinaryPath, err = os.Executable(); err != nil {
			return nil, errors.New("cannot determine agent executable for capture")
		}
	}
	c := agentCapture{cfg: cfg, profile: p, cache: filepath.Join(cfg.WorkDir, "capture-cache")}
	if _, err := c.authorize(context.Background()); err != nil {
		return nil, err
	}
	return c.execute, nil
}

func captureDirectory(path string, allowed []string) bool {
	if !filepath.IsAbs(path) || IsRclone(path) || strings.HasPrefix(filepath.ToSlash(path), "//") {
		return false
	}
	// Don't clean away a symlink followed by '..' and then pass the
	// uncleaned path to Restic. Allow a trailing directory separator.
	clean := filepath.Clean(path)
	if raw := filepath.FromSlash(path); raw != clean && raw != clean+string(os.PathSeparator) {
		return false
	}
	canonical, err := agent.ValidateAllowedPath(path, allowed)
	if err != nil || canonical != clean {
		return false
	}
	info, err := os.Lstat(canonical)
	return err == nil && info.IsDir()
}

func (c agentCapture) authorize(ctx context.Context) (string, error) {
	p := c.profile
	if !captureDirectory(p.Source, c.cfg.AllowedSources) || !captureDirectory(p.Repo, c.cfg.AllowedRepos) {
		return "", errors.New("capture source and repository must be real absolute local directories within their allowed roots")
	}
	// Work/cache may not exist yet. Reject link redirections, including a
	// cache link into the source or repository created between tasks.
	for _, dir := range []string{c.cfg.StateDir, c.cfg.WorkDir, c.cache} {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", agent.ErrPathNotAllowed
		}
		if resolved, err := agent.CanonicalPath(abs); err != nil || resolved != abs {
			return "", agent.ErrPathNotAllowed
		}
	}
	if agent.CheckNoOverlap([]string{p.Source}, []string{p.Repo}) != nil ||
		agent.CheckNoOverlap([]string{p.Source, p.Repo}, c.cfg.LocalExclusions()) != nil {
		return "", agent.ErrPathOverlap
	}
	return capturePassword(ctx, filepath.Join(c.cfg.StateDir, "capture.password"))
}

func capturePassword(ctx context.Context, path string) (string, error) {
	const maxBytes = 4096
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() > maxBytes {
		return "", errCapturePassword
	}
	f, err := os.Open(path)
	if err != nil {
		return "", errCapturePassword
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(before, info) || !privateCaptureFile(ctx, path, info) {
		return "", errCapturePassword
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(raw) > maxBytes {
		return "", errCapturePassword
	}
	password := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if strings.TrimSpace(password) == "" || strings.ContainsAny(password, "\x00\r\n") {
		return "", errCapturePassword
	}
	return password, nil
}

func privateCaptureFile(ctx context.Context, path string, info os.FileInfo) bool {
	if runtime.GOOS != "windows" {
		return info.Mode().Perm() == 0o400 || info.Mode().Perm() == 0o600
	}
	// Windows FileMode doesn't report ACLs. Use only the system ACL reader,
	// passing the local file as data, never interpolated into the command.
	const checkACL = `$ErrorActionPreference = 'Stop'
	$me = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
	$acl = Get-Acl -LiteralPath $env:DUOBEI_CAPTURE_FILE
	$rules = $acl.GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier])
	if (!$rules.Count) { exit 1 }
	foreach ($rule in $rules) {
		if ($rule.AccessControlType -eq 'Allow' -and $rule.IdentityReference.Value -notin @($me,'S-1-5-18','S-1-5-32-544')) { exit 1 }
	}`
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	bin := filepath.Join(os.Getenv("SystemRoot"), `System32\WindowsPowerShell\v1.0\powershell.exe`)
	if !filepath.IsAbs(bin) {
		return false
	}
	cmd := exec.CommandContext(ctx, bin, "-NoProfile", "-NonInteractive", "-Command", checkACL)
	cmd.Env = append(os.Environ(), "DUOBEI_CAPTURE_FILE="+path)
	return cmd.Run() == nil
}

// A probe can be slow. Recheck local authorization on both sides of it so
// neither a successful probe nor a successful backup alone grants permission.
func (c agentCapture) verifyRepo(ctx context.Context, r *ResticEngine) (string, bool) {
	password, err := c.authorize(ctx)
	if err != nil || ctx.Err() != nil {
		return "", false
	}
	config, err := r.ProbeReadOnly(ctx, c.profile.Repo, password, c.cache)
	if err != nil || config.ID != c.profile.NativeID {
		return "", false
	}
	current, err := c.authorize(ctx)
	return password, err == nil && current == password && ctx.Err() == nil
}

func (c agentCapture) execute(ctx context.Context, attempt string, start protocol.TaskStartPayload, _ func(int, string)) protocol.TaskResultPayload {
	failed := protocol.TaskResultPayload{Outcome: "failed", ExitCode: -1}
	var id string
	if start.Op != protocol.CaptureOp || start.Secrets != nil || json.Unmarshal(start.Spec, &id) != nil || id != c.profile.NativeID || ctx.Err() != nil {
		return failed
	}
	r := NewResticEngine()
	password, ok := c.verifyRepo(ctx, r)
	if !ok {
		return failed
	}
	// Single-device guard across processes sharing this identity. A crash
	// leaves the marker for operator inspection, not automatic takeover.
	marker := filepath.Join(c.cfg.StateDir, "capture.busy")
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return failed
	}
	defer os.Remove(marker)
	if err := errors.Join(json.NewEncoder(f).Encode(attempt), f.Sync(), f.Close()); err != nil {
		return failed
	}
	res, err := r.Backup(ctx, BackupSpec{
		RepoPath: c.profile.Repo, Password: password, CacheDir: c.cache, WorkDir: c.cfg.WorkDir,
		Paths: []string{c.profile.Source}, Tags: []string{"duobei:" + attempt},
	}, nil)
	// A killed tool or failed post-write check is not proof of failure.
	unknown := protocol.TaskResultPayload{Outcome: "unknown", ExitCode: -1}
	if res == nil {
		return failed
	} // did not start
	if res.RetryClass == "cancelled" || res.RetryClass == "timeout" || res.ExitCode < 0 {
		return unknown
	}
	if err != nil || !res.Complete || res.Outcome != "succeeded" {
		if res.ExitCode == 0 || (res.SnapshotID != "" && res.ExitCode != 3) {
			return unknown
		}
		return failed
	}
	if !captureID.MatchString(res.SnapshotID) {
		return unknown
	}
	// Finish the read-only identity check even if the connection was lost
	// just after Restic exited successfully. Never start a new backup here.
	verify, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if current, ok := c.verifyRepo(verify, r); !ok || current != password {
		return unknown
	}
	// Read the exact snapshot back rather than trusting a summary or a latest
	// snapshot on a repository which could also contain unrelated history.
	args := []string{"--no-lock", "--cache-dir", c.cache, "snapshots", "--json", "--", res.SnapshotID}
	raw, _, code, err := r.runCaptured(verify, c.profile.Repo, password, args, 15*time.Second)
	var snapshots []Snapshot
	if err != nil || code != 0 || json.Unmarshal(raw, &snapshots) != nil || len(snapshots) != 1 ||
		snapshots[0].ID != res.SnapshotID || len(snapshots[0].Tags) != 1 || snapshots[0].Tags[0] != "duobei:"+attempt {
		return unknown
	}
	// Construct an allowlisted result; even redacted tool output can reveal paths.
	return protocol.TaskResultPayload{Outcome: "succeeded", Complete: true, SnapshotID: res.SnapshotID}
}
