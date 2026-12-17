package hooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ACnoway/duobei/internal/engine"
)

var ErrScriptsDisabledOnNode = errors.New("custom shell scripts are disabled on this node (must be enabled locally)")

type ScriptSpec struct {
	HookID         string            `json:"hookId"`
	HookRev        int               `json:"hookRev"`
	Phase          string            `json:"phase"` // pre, post_success, finally
	Interpreter    string            `json:"interpreter"`
	Args           []string          `json:"args,omitempty"`
	Body           string            `json:"body"`
	WorkDir        string            `json:"workdir,omitempty"`
	RunAs          string            `json:"runAs,omitempty"`
	TimeoutSeconds int               `json:"timeoutSeconds"`
	AllowedEnv     map[string]string `json:"allowedEnv,omitempty"`
	RedactSecrets  []string          `json:"-"`
}

type ScriptResult struct {
	State         string `json:"state"` // succeeded, failed, timeout, rejected
	ExitCode      int    `json:"exitCode"`
	DurationMs    int64  `json:"durationMs"`
	OutputExcerpt string `json:"outputExcerpt"`
	Reason        string `json:"reason,omitempty"`
}

// RunScript executes a versioned script with local authorization enforcement, isolated working dir,
// minimal sanitized environment (no agent/tool/vault credentials), and process-group timeout termination.
func RunScript(ctx context.Context, nodeScriptsEnabled bool, baseWorkDir string, spec ScriptSpec) ScriptResult {
	start := time.Now()
	if !nodeScriptsEnabled {
		return ScriptResult{
			State:         "rejected",
			ExitCode:      -1,
			DurationMs:    time.Since(start).Milliseconds(),
			Reason:        "SCRIPTS_DISABLED_ON_NODE",
			OutputExcerpt: ErrScriptsDisabledOnNode.Error(),
		}
	}

	interp := strings.TrimSpace(spec.Interpreter)
	if interp == "" {
		interp = "/bin/sh"
	}
	timeout := time.Duration(spec.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if timeout > 30*time.Minute {
		timeout = 30 * time.Minute
	}

	if baseWorkDir == "" {
		baseWorkDir = os.TempDir()
	}
	_ = os.MkdirAll(baseWorkDir, 0o700)
	isoDir, err := os.MkdirTemp(baseWorkDir, "duobei-hook-*")
	if err != nil {
		return ScriptResult{State: "failed", ExitCode: -1, Reason: "WORKDIR_ERROR", OutputExcerpt: err.Error()}
	}
	defer os.RemoveAll(isoDir)

	scriptFile := filepath.Join(isoDir, "hook.script")
	if err := os.WriteFile(scriptFile, []byte(spec.Body), 0o700); err != nil {
		return ScriptResult{State: "failed", ExitCode: -1, Reason: "WRITE_ERROR", OutputExcerpt: err.Error()}
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := append([]string{scriptFile}, spec.Args...)
	cmd := exec.CommandContext(runCtx, interp, args...)
	if spec.WorkDir != "" {
		cmd.Dir = spec.WorkDir
	} else {
		cmd.Dir = isoDir
	}

	// Strict minimal environment: NEVER inherit RESTIC_*, DUOBEI_*, vault keys, or host secrets.
	cleanEnv := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=" + isoDir,
		"TMPDIR=" + isoDir,
		"DUOBEI_HOOK_ID=" + spec.HookID,
		"DUOBEI_HOOK_PHASE=" + spec.Phase,
	}
	for k, v := range spec.AllowedEnv {
		ku := strings.ToUpper(strings.TrimSpace(k))
		if ku == "" || strings.HasPrefix(ku, "RESTIC_") || strings.HasPrefix(ku, "DUOBEI_KEY") || strings.HasPrefix(ku, "RCLONE_") {
			continue
		}
		cleanEnv = append(cleanEnv, fmt.Sprintf("%s=%s", k, v))
	}
	cmd.Env = cleanEnv

	if err := setupScriptProcess(cmd, spec.RunAs); err != nil {
		return ScriptResult{State: "failed", ExitCode: -1, Reason: "RUNAS_ERROR", OutputExcerpt: err.Error()}
	}

	var outBuf cappedBuffer
	outBuf.max = 64 * 1024
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf

	if err := cmd.Start(); err != nil {
		return ScriptResult{State: "failed", ExitCode: -1, DurationMs: time.Since(start).Milliseconds(), Reason: "START_ERROR", OutputExcerpt: err.Error()}
	}

	done := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			killScriptProcessGroup(cmd)
		case <-done:
		}
	}()

	waitErr := cmd.Wait()
	close(done)

	elapsed := time.Since(start).Milliseconds()
	excerpt := engine.Redact(strings.TrimSpace(outBuf.String()), spec.RedactSecrets)

	if runCtx.Err() != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return ScriptResult{
				State:         "timeout",
				ExitCode:      -1,
				DurationMs:    elapsed,
				Reason:        "HOOK_TIMEOUT",
				OutputExcerpt: excerpt,
			}
		}
		return ScriptResult{
			State:         "failed",
			ExitCode:      -1,
			DurationMs:    elapsed,
			Reason:        "HOOK_CANCELLED",
			OutputExcerpt: excerpt,
		}
	}

	if waitErr != nil {
		code := -1
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			code = ee.ExitCode()
		}
		return ScriptResult{
			State:         "failed",
			ExitCode:      code,
			DurationMs:    elapsed,
			Reason:        "NON_ZERO_EXIT",
			OutputExcerpt: excerpt,
		}
	}

	return ScriptResult{
		State:         "succeeded",
		ExitCode:      0,
		DurationMs:    elapsed,
		OutputExcerpt: excerpt,
	}
}

type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	remain := c.max - c.buf.Len()
	if remain > 0 {
		if len(p) > remain {
			p = p[:remain]
		}
		_, _ = c.buf.Write(p)
	}
	return origLen, nil
}

func (c *cappedBuffer) String() string {
	return c.buf.String()
}

var _ io.Writer = (*cappedBuffer)(nil)
