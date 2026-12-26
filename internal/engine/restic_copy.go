package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
)

type CopySpec struct {
	SrcRepoPath       string
	SrcPassword       string
	DstRepoPath       string
	DstPassword       string
	CacheDir          string
	SourceSnapshotID  string
	InitTargetIfEmpty bool
	Timeout           time.Duration
	// Recheck mutable permissions after a potentially slow target lookup, before writing.
	BeforeCopy func(context.Context) error `json:"-"`
}

type CopyResult struct {
	Outcome          string `json:"outcome"` // succeeded, failed
	SourceSnapshotID string `json:"sourceSnapshotId"`
	TargetSnapshotID string `json:"targetSnapshotId,omitempty"`
	AlreadyPresent   bool   `json:"alreadyPresent,omitempty"`
	RetryClass       string `json:"retryClass,omitempty"`
	SafeMessage      string `json:"safeMessage,omitempty"`
}

type CheckResult struct {
	Passed      bool   `json:"passed"`
	Kind        string `json:"kind"` // restic_check, restic_check_read_data
	SafeMessage string `json:"safeMessage"`
}

type ForgetSpec struct {
	RepoPath    string
	Password    string
	CacheDir    string
	SnapshotIDs []string
	RunPrune    bool
	Timeout     time.Duration
}

type ForgetResult struct {
	ForgottenIDs  []string `json:"forgottenIds"`
	ForgetOK      bool     `json:"forgetOk"`
	ForgetMessage string   `json:"forgetMessage"`
	PruneExecuted bool     `json:"pruneExecuted"`
	PruneOK       bool     `json:"pruneOk"`
	PruneMessage  string   `json:"pruneMessage,omitempty"`
}

func copyListFailure(sid, phase string, err error) *CopyResult {
	class := phase + "_copy_list_failed"
	switch {
	case errors.Is(err, errRepositoryLocked):
		class = "repo_locked"
	case errors.Is(err, errSnapshotListTimeout):
		class = "timeout"
	}
	return &CopyResult{Outcome: "failed", SourceSnapshotID: sid, RetryClass: class, SafeMessage: "cannot inspect target snapshots"}
}

// CopySnapshot copies an exact snapshot ID from source repository to an independent target repository.
// Never uses `latest`; identifies true target snapshot ID even when snapshot was previously copied.
func (r *ResticEngine) CopySnapshot(ctx context.Context, spec CopySpec) (*CopyResult, error) {
	sid := spec.SourceSnapshotID
	if err := ValidateSnapshotID(sid); err != nil {
		return nil, err
	}
	if IsRclone(spec.SrcRepoPath) {
		return nil, errors.New("网盘不能作为跨仓复制源")
	}
	if IsRclone(spec.DstRepoPath) {
		if err := r.CheckRemote(spec.DstRepoPath); err != nil {
			return nil, err
		}
		if spec.InitTargetIfEmpty || !filepath.IsAbs(spec.SrcRepoPath) || len(sid) != 64 {
			return nil, errors.New("网盘复制要求本机硬盘源、完整快照 ID 和已初始化的目标仓库")
		}
	}
	if err := os.MkdirAll(spec.CacheDir, 0o700); err != nil {
		return nil, err
	}

	// Initialize independent target repo if requested and target directory is empty.
	if spec.InitTargetIfEmpty {
		if r.CheckLocalRepo != nil {
			if err := r.CheckLocalRepo(spec.DstRepoPath); err != nil {
				return nil, err
			}
		}
		if err := agent.CheckEmptyDir(spec.DstRepoPath); err == nil {
			if err := os.MkdirAll(spec.DstRepoPath, 0o750); err != nil {
				return nil, err
			}
			initArgs := []string{
				"--cache-dir", spec.CacheDir,
				"init", "--from-repo", spec.SrcRepoPath, "--copy-chunker-params",
			}
			stdout, stderr, code, runErr := r.runDualCaptured(ctx, spec.DstRepoPath, spec.DstPassword, spec.SrcRepoPath, spec.SrcPassword, initArgs, 60*time.Second)
			if runErr != nil || code != 0 {
				class, msg := classifyResticError(code, stderr, stdout, spec.DstPassword)
				return &CopyResult{Outcome: "failed", SourceSnapshotID: sid, RetryClass: class, SafeMessage: msg}, fmt.Errorf("[%s] %s", class, msg)
			}
		}
	}

	// Check if already present on target before copy (matching by id or original).
	preSnaps, err := r.ListSnapshots(ctx, spec.DstRepoPath, spec.DstPassword, spec.CacheDir, false)
	if err != nil {
		// An earlier copy might have finished before its caller timed out.
		// A failed lookup is not evidence that the snapshot is absent.
		return copyListFailure(sid, "pre", err), err
	}
	if existingID := findCopiedSnapshot(preSnaps, sid); existingID != "" {
		return &CopyResult{
			Outcome:          "succeeded",
			SourceSnapshotID: sid,
			TargetSnapshotID: existingID,
			AlreadyPresent:   true,
			SafeMessage:      fmt.Sprintf("snapshot %s already present on target as %s", sid, existingID),
		}, nil
	}

	if spec.BeforeCopy != nil {
		if err := spec.BeforeCopy(ctx); err != nil {
			return nil, err
		}
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	copyArgs := []string{"--cache-dir", spec.CacheDir, "copy", "--from-repo", spec.SrcRepoPath, "--", sid}
	stdout, stderr, code, runErr := r.runDualCaptured(ctx, spec.DstRepoPath, spec.DstPassword, spec.SrcRepoPath, spec.SrcPassword, copyArgs, timeout)
	if runErr != nil || code != 0 {
		class, msg := classifyResticError(code, stderr, stdout, spec.DstPassword)
		if errors.Is(runErr, context.DeadlineExceeded) && ctx.Err() == nil && class == "tool_error" {
			class, msg = "timeout", "restic copy timed out"
		}
		// Arbitrary provider output can include account identifiers and signed URLs.
		if IsRclone(spec.DstRepoPath) && class == "tool_error" {
			msg = "网盘复制失败，请检查 Rclone 授权和仓库状态"
		}
		msg = Redact(msg, []string{spec.SrcPassword, spec.DstPassword})
		return &CopyResult{Outcome: "failed", SourceSnapshotID: sid, RetryClass: class, SafeMessage: msg}, fmt.Errorf("[%s] %s", class, msg)
	}

	// Resolve true target snapshot ID from target repository snapshot metadata.
	postSnaps, err := r.ListSnapshots(ctx, spec.DstRepoPath, spec.DstPassword, spec.CacheDir, false)
	if err != nil {
		return copyListFailure(sid, "post", err), err
	}
	targetID := findCopiedSnapshot(postSnaps, sid)
	if targetID == "" {
		return &CopyResult{
			Outcome:          "failed",
			SourceSnapshotID: sid,
			RetryClass:       "missing_target_snapshot",
			SafeMessage:      "copy exited 0 but target snapshot mapping could not be verified",
		}, errors.New("copied target snapshot not found")
	}

	return &CopyResult{
		Outcome:          "succeeded",
		SourceSnapshotID: sid,
		TargetSnapshotID: targetID,
		SafeMessage:      fmt.Sprintf("copied %s -> %s", sid, targetID),
	}, nil
}

// CheckRepo executes `restic check` (structural) or `restic check --read-data` (full data readback).
func (r *ResticEngine) CheckRepo(ctx context.Context, repoPath, password, cacheDir string, readData bool) (*CheckResult, error) {
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, err
	}
	args := []string{"--cache-dir", cacheDir, "check"}
	kind := "restic_check"
	if readData {
		args = append(args, "--read-data")
		kind = "restic_check_read_data"
	}
	stdout, stderr, code, runErr := r.runCaptured(ctx, repoPath, password, args, 20*time.Minute)
	if runErr != nil || code != 0 {
		_, msg := classifyResticError(code, stderr, stdout, password)
		return &CheckResult{Passed: false, Kind: kind, SafeMessage: msg}, errors.New(msg)
	}
	return &CheckResult{Passed: true, Kind: kind, SafeMessage: "repository check passed"}, nil
}

// ForgetAndPrune removes ONLY exact snapshot IDs and optionally runs prune, reporting each phase separately.
func (r *ResticEngine) ForgetAndPrune(ctx context.Context, spec ForgetSpec) (*ForgetResult, error) {
	if len(spec.SnapshotIDs) == 0 {
		return nil, errors.New("at least one explicit snapshot ID is required for forget")
	}
	for _, id := range spec.SnapshotIDs {
		if err := ValidateSnapshotID(id); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(spec.CacheDir, 0o700); err != nil {
		return nil, err
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}

	res := &ForgetResult{ForgottenIDs: append([]string(nil), spec.SnapshotIDs...)}
	forgetArgs := append([]string{"--cache-dir", spec.CacheDir, "forget", "--"}, spec.SnapshotIDs...)
	stdout, stderr, code, runErr := r.runCaptured(ctx, spec.RepoPath, spec.Password, forgetArgs, timeout)
	if runErr != nil || code != 0 {
		_, msg := classifyResticError(code, stderr, stdout, spec.Password)
		res.ForgetOK = false
		res.ForgetMessage = msg
		return res, errors.New(msg)
	}
	res.ForgetOK = true
	res.ForgetMessage = fmt.Sprintf("forgot %d snapshot(s)", len(spec.SnapshotIDs))

	if spec.RunPrune {
		res.PruneExecuted = true
		pOut, pErr, pCode, pRunErr := r.runCaptured(ctx, spec.RepoPath, spec.Password, []string{"--cache-dir", spec.CacheDir, "prune"}, timeout)
		if pRunErr != nil || pCode != 0 {
			_, msg := classifyResticError(pCode, pErr, pOut, spec.Password)
			res.PruneOK = false
			res.PruneMessage = msg
			return res, errors.New(msg)
		}
		res.PruneOK = true
		res.PruneMessage = "prune completed"
	}
	return res, nil
}

func (r *ResticEngine) runDualCaptured(ctx context.Context, dstRepo, dstPass, srcRepo, srcPass string, args []string, timeout time.Duration) ([]byte, []byte, int, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, r.bin(), args...)
	setupProcessGroup(cmd)
	if IsRclone(srcRepo) {
		return nil, nil, -1, agent.ErrPathNotAllowed
	}
	if r.CheckLocalRepo != nil {
		if err := r.CheckLocalRepo(srcRepo); err != nil {
			return nil, nil, -1, err
		}
	}
	if err := r.CheckRemote(dstRepo); err != nil {
		return nil, nil, -1, err
	}
	env := resticEnv(dstRepo, dstPass, "")
	env = append(env, "RESTIC_FROM_REPOSITORY="+srcRepo, "RESTIC_FROM_PASSWORD="+srcPass)
	cmd.Env = env
	if err := r.configureCloud(runCtx, cmd, dstRepo); err != nil {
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
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	if err != nil && runCtx.Err() != nil {
		err = runCtx.Err()
	}
	return stdout.Bytes(), stderr.Bytes(), code, err
}

func findCopiedSnapshot(snaps []Snapshot, sourceID string) string {
	for _, s := range snaps {
		if s.Original == sourceID || s.ID == sourceID {
			return s.ID
		}
	}
	return ""
}
