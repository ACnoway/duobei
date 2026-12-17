package hooks_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ACnoway/duobei/internal/hooks"
)

func TestMaintenanceWindowAndWatchdogRecovery(t *testing.T) {
	win := hooks.MaintenanceWindow{
		Enabled:              true,
		Timezone:             "UTC",
		StartHHMM:            "02:00",
		EndHHMM:              "04:00",
		MaxDowntimeSeconds:   60,
		RestartMarginSeconds: 20,
	}

	inWin := time.Date(2026, 12, 17, 2, 30, 0, 0, time.UTC)
	if _, err := hooks.CheckWindow(win, inWin); err != nil {
		t.Fatalf("expected inside window, got %v", err)
	}

	outWin := time.Date(2026, 12, 17, 5, 0, 0, 0, time.UTC)
	if _, err := hooks.CheckWindow(win, outWin); !errors.Is(err, hooks.ErrOutsideMaintenanceWindow) {
		t.Fatalf("expected ErrOutsideMaintenanceWindow, got %v", err)
	}

	nearEnd := time.Date(2026, 12, 17, 3, 59, 45, 0, time.UTC)
	if _, err := hooks.CheckWindow(win, nearEnd); !errors.Is(err, hooks.ErrInsufficientWindow) {
		t.Fatalf("expected ErrInsufficientWindow, got %v", err)
	}

	// Test watchdog recovery when deadline expires
	dir := t.TempDir()
	marker := filepath.Join(dir, "svc-restarted.marker")
	statePath := filepath.Join(dir, "recovery-att1.json")
	nowMs := time.Now().UTC().UnixMilli()
	st := hooks.WatchdogState{
		AttemptID:       "att1",
		AgentPID:        os.Getpid(),
		StoppedServices: []string{marker},
		Kind:            "mock",
		StoppedAt:       nowMs,
		DeadlineAt:      nowMs + 100, // expires in 100ms
	}
	if err := hooks.WriteState(statePath, st); err != nil {
		t.Fatalf("WriteState: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := hooks.RunWatchdogLoop(ctx, statePath); err != nil {
		t.Fatalf("RunWatchdogLoop: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected watchdog to recover mock service marker: %v", err)
	}
	after, err := hooks.ReadState(statePath)
	if err != nil || !after.Recovered {
		t.Fatalf("expected state recovered=true, got %+v err=%v", after, err)
	}
}
