package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

var (
	ErrOutsideMaintenanceWindow = errors.New("current time is outside configured maintenance window")
	ErrInsufficientWindow       = errors.New("remaining maintenance window is insufficient for safe stop and restart")
	ErrServiceControlDisabled   = errors.New("docker/service maintenance is not enabled on this node")
)

type MaintenanceWindow struct {
	Enabled              bool     `json:"enabled"`
	Timezone             string   `json:"timezone"`             // IANA timezone, e.g. "Asia/Shanghai"
	StartHHMM            string   `json:"startHHMM"`            // e.g. "02:00"
	EndHHMM              string   `json:"endHHMM"`              // e.g. "04:00"
	MaxDowntimeSeconds   int      `json:"maxDowntimeSeconds"`   // hard upper bound, e.g. 120
	RestartMarginSeconds int      `json:"restartMarginSeconds"` // reserved time for restart, e.g. 20
	DockerContainers     []string `json:"dockerContainers,omitempty"`
	HealthCheckURL       string   `json:"healthCheckUrl,omitempty"`
	HealthCheckTimeoutS  int      `json:"healthCheckTimeoutSeconds,omitempty"`
}

type WatchdogState struct {
	AttemptID        string   `json:"attemptId"`
	AgentPID         int      `json:"agentPid"`
	StoppedServices  []string `json:"stoppedServices"` // ONLY services that were originally running
	Kind             string   `json:"kind"`            // "docker" or "mock"
	StoppedAt        int64    `json:"stoppedAt"`
	DeadlineAt       int64    `json:"deadlineAt"`
	Recovered        bool     `json:"recovered"`
	RecoveredAt      int64    `json:"recoveredAt,omitempty"`
	RecoveredBy      string   `json:"recoveredBy,omitempty"` // "agent" or "watchdog"
	ActualDowntimeMs int64    `json:"actualDowntimeMs,omitempty"`
	HealthCheckURL   string   `json:"healthCheckUrl,omitempty"`
	HealthOK         bool     `json:"healthOk,omitempty"`
	LastError        string   `json:"lastError,omitempty"`
}

// CheckWindow verifies whether now falls inside the maintenance window with enough margin for safe restart.
func CheckWindow(win MaintenanceWindow, now time.Time) (time.Duration, error) {
	if !win.Enabled {
		return 0, nil
	}
	tz := win.Timezone
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return 0, fmt.Errorf("invalid timezone %q: %w", tz, err)
	}
	localNow := now.In(loc)

	startMin, err := parseHHMM(win.StartHHMM)
	if err != nil {
		return 0, fmt.Errorf("invalid startHHMM: %w", err)
	}
	endMin, err := parseHHMM(win.EndHHMM)
	if err != nil {
		return 0, fmt.Errorf("invalid endHHMM: %w", err)
	}
	curMin := localNow.Hour()*60 + localNow.Minute()

	var remaining time.Duration
	if startMin == endMin {
		// 24h open window (useful for tests or always-allowed windows)
		remaining = 24 * time.Hour
	} else if startMin < endMin {
		if curMin < startMin || curMin >= endMin {
			return 0, ErrOutsideMaintenanceWindow
		}
		remaining = time.Duration(endMin-curMin)*time.Minute - time.Duration(localNow.Second())*time.Second
	} else {
		// Cross-midnight window, e.g. 23:00 - 02:00
		if curMin < startMin && curMin >= endMin {
			return 0, ErrOutsideMaintenanceWindow
		}
		if curMin >= startMin {
			remaining = time.Duration((24*60-curMin)+endMin)*time.Minute - time.Duration(localNow.Second())*time.Second
		} else {
			remaining = time.Duration(endMin-curMin)*time.Minute - time.Duration(localNow.Second())*time.Second
		}
	}

	margin := win.RestartMarginSeconds
	if margin <= 0 {
		margin = 15
	}
	minRequired := time.Duration(margin+10) * time.Second
	if remaining < minRequired {
		return remaining, fmt.Errorf("%w: remaining=%s required=%s", ErrInsufficientWindow, remaining, minRequired)
	}
	return remaining, nil
}

// StartIndependentWatchdog writes the recovery state file and spawns a detached `duobei watchdog`
// process that guarantees service restart even if the Agent crashes or is killed.
func StartIndependentWatchdog(binaryPath, statePath string, state WatchdogState) (*os.Process, error) {
	if err := WriteState(statePath, state); err != nil {
		return nil, err
	}
	if binaryPath == "" {
		var err error
		binaryPath, err = os.Executable()
		if err != nil {
			return nil, err
		}
	}
	cmd := exec.Command(binaryPath, "watchdog", "--state", statePath)
	detachProcess(cmd)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("spawn independent watchdog: %w", err)
	}
	proc := cmd.Process
	_ = cmd.Process.Release()
	return proc, nil
}

// RunWatchdogLoop executes inside the detached `duobei watchdog` process.
// It waits until either state.Recovered becomes true, the deadline expires, or AgentPID dies.
func RunWatchdogLoop(ctx context.Context, statePath string) error {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		st, err := ReadState(statePath)
		if err != nil {
			// State file removed or unreadable; stop watching.
			return nil
		}
		if st.Recovered {
			return nil
		}

		nowMs := time.Now().UTC().UnixMilli()
		deadlineReached := nowMs >= st.DeadlineAt
		agentDead := st.AgentPID > 0 && !isProcessAlive(st.AgentPID)

		if deadlineReached || agentDead {
			reason := "deadline_exceeded"
			if agentDead {
				reason = "agent_exited"
			}
			recErr := RecoverServices(ctx, st)
			st.Recovered = true
			st.RecoveredAt = time.Now().UTC().UnixMilli()
			st.RecoveredBy = "watchdog:" + reason
			st.ActualDowntimeMs = st.RecoveredAt - st.StoppedAt
			if recErr != nil {
				st.LastError = recErr.Error()
			}
			if st.HealthCheckURL != "" {
				st.HealthOK = CheckHealthHTTP(ctx, st.HealthCheckURL, 15*time.Second) == nil
			}
			_ = WriteState(statePath, *st)
			return recErr
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// SnapshotRunningDocker returns only the subset of containers that are currently running.
// Originally stopped containers are excluded so recovery never accidentally starts them.
func SnapshotRunningDocker(ctx context.Context, containers []string) ([]string, error) {
	running := make([]string, 0, len(containers))
	for _, c := range containers {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		out, err := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{.State.Running}}", c).CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("inspect container %s: %w (%s)", c, err, strings.TrimSpace(string(out)))
		}
		if strings.TrimSpace(string(out)) == "true" {
			running = append(running, c)
		}
	}
	return running, nil
}

// StopDockerContainers gracefully stops the specified containers.
func StopDockerContainers(ctx context.Context, containers []string) error {
	for _, c := range containers {
		out, err := exec.CommandContext(ctx, "docker", "stop", "-t", "10", c).CombinedOutput()
		if err != nil {
			return fmt.Errorf("stop container %s: %w (%s)", c, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// RecoverServices restarts all services recorded in WatchdogState.
func RecoverServices(ctx context.Context, st *WatchdogState) error {
	if st == nil || len(st.StoppedServices) == 0 {
		return nil
	}
	if st.Kind == "mock" {
		// Used in automated tests without requiring Docker daemon.
		for _, marker := range st.StoppedServices {
			_ = os.WriteFile(marker, []byte("started\n"), 0o600)
		}
		return nil
	}
	var errs []string
	for _, c := range st.StoppedServices {
		out, err := exec.CommandContext(ctx, "docker", "start", c).CombinedOutput()
		if err != nil {
			errs = append(errs, fmt.Sprintf("start %s: %v (%s)", c, err, strings.TrimSpace(string(out))))
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// RecoverPendingOnStartup scans workDir for any unrecovered watchdog state files left by a crash.
func RecoverPendingOnStartup(ctx context.Context, workDir string) {
	matches, err := filepath.Glob(filepath.Join(workDir, "recovery-*.json"))
	if err != nil {
		return
	}
	for _, p := range matches {
		st, err := ReadState(p)
		if err != nil || st.Recovered {
			continue
		}
		_ = RecoverServices(ctx, st)
		st.Recovered = true
		st.RecoveredAt = time.Now().UTC().UnixMilli()
		st.RecoveredBy = "agent_startup"
		st.ActualDowntimeMs = st.RecoveredAt - st.StoppedAt
		_ = WriteState(p, *st)
	}
}

func CheckHealthHTTP(ctx context.Context, url string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 3 * time.Second}
	var lastErr error
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return nil
			}
			lastErr = fmt.Errorf("health check returned HTTP %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if lastErr == nil {
		lastErr = errors.New("health check timed out")
	}
	return lastErr
}

func WriteState(path string, st WatchdogState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func ReadState(path string) (*WatchdogState, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var st WatchdogState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func parseHHMM(s string) (int, error) {
	var h, m int
	if _, err := fmt.Sscanf(strings.TrimSpace(s), "%d:%d", &h, &m); err != nil {
		return 0, err
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, fmt.Errorf("out of range: %s", s)
	}
	return h*60 + m, nil
}
