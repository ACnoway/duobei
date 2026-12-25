package engine

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/protocol"
)

func captureFixture(t *testing.T) agent.Config {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := func(name string) string {
		p := filepath.Join(root, name)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := agent.Config{
		StateDir: dir("state"), WorkDir: dir("work"), AllowedSources: []string{root}, AllowedRepos: []string{root},
		Capture: &protocol.CaptureProfile{Source: dir("source files"), Repo: dir("repo"), NativeID: strings.Repeat("a", 64)},
	}
	if err := os.WriteFile(filepath.Join(cfg.StateDir, "capture.password"), []byte("local secret\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestAgentCaptureLocalPolicy(t *testing.T) {
	if run, err := NewAgentCapture(agent.Config{}); err != nil || run != nil {
		t.Fatal("capture must be disabled by default")
	}
	for name, change := range map[string]func(*agent.Config){
		"short id":       func(c *agent.Config) { c.Capture.NativeID = "abcdef12" },
		"nonhex id":      func(c *agent.Config) { c.Capture.NativeID = strings.Repeat("x", 64) },
		"relative":       func(c *agent.Config) { c.Capture.Source = "source files" },
		"remote":         func(c *agent.Config) { c.Capture.Repo = "rclone:drive:folder" },
		"unknown source": func(c *agent.Config) { c.AllowedSources = []string{c.Capture.Repo} },
		"no repo grant":  func(c *agent.Config) { c.AllowedRepos = nil },
		"missing repo":   func(c *agent.Config) { c.Capture.Repo = filepath.Join(c.Capture.Repo, "missing") },
		"file":           func(c *agent.Config) { c.Capture.Source = filepath.Join(c.StateDir, "capture.password") },
		"overlap":        func(c *agent.Config) { c.Capture.Repo = c.Capture.Source },
		"state":          func(c *agent.Config) { c.Capture.Source = c.StateDir },
		"work":           func(c *agent.Config) { c.WorkDir = filepath.Join(c.Capture.Repo, "work") },
		"binary":         func(c *agent.Config) { c.BinaryPath = filepath.Join(c.Capture.Source, "agent") },
		"protected key":  func(c *agent.Config) { c.ProtectedPaths = []string{filepath.Join(c.Capture.Source, "tls.key")} },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := captureFixture(t)
			change(&cfg)
			if run, err := NewAgentCapture(cfg); err == nil || run != nil {
				t.Fatal("accepted invalid profile")
			}
		})
	}
}

func TestAgentCapturePasswordPolicy(t *testing.T) {
	cfg := captureFixture(t)
	path := filepath.Join(cfg.StateDir, "capture.password")
	reject := func() {
		t.Helper()
		if run, err := NewAgentCapture(cfg); run != nil || err != errCapturePassword {
			t.Fatalf("expected generic password error, got %v", err)
		}
	}
	for _, bad := range []string{"", " \r\n", "one\ntwo", "secret\x00", strings.Repeat("x", 4097)} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		reject()
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	reject()
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.WriteFile(path, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	reject()
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".original", path); err != nil {
		t.Fatal(err)
	}
	reject()
}

func TestAgentCaptureProtocolBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX Restic stand-in")
	}
	cfg := captureFixture(t)
	p := cfg.Capture
	tool := filepath.Join(t.TempDir(), "restic")
	const script = `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$0.calls"
[ "$RESTIC_PASSWORD" = 'local secret' ] && [ "$RESTIC_REPOSITORY" = "$TEST_REPO" ] || exit 1
case " $* " in
  *' cat '*)
    id=$TEST_ID
    if [ "$MODE" = wrong ] || { [ "$MODE" = changed ] && [ -f "$0.backed" ]; }; then id=$TEST_SNAPSHOT; fi
    if [ "$MODE" = revoke ]; then chmod 644 "$TEST_PASSWORD_FILE"; fi
    printf '{"id":"%s"}\n' "$id" ;;
  *' snapshots '*)
    [ "$6" = '--' ] && [ "$7" = "$TEST_SNAPSHOT" ] || exit 1
    tag='duobei:unused'
    if [ "$MODE" = stale ]; then tag='duobei:other'; fi
    printf '[{"id":"%s","tags":["%s"]}]\n' "$TEST_SNAPSHOT" "$tag" ;;
  *' backup '*)
    [ "$#" = 8 ] && [ "$5" = '--tag' ] && [ "$6" = 'duobei:unused' ] && [ "$7" = '--' ] && [ "$8" = "$TEST_SOURCE" ] || exit 1
    : > "$0.backed"
    printf 'raw stderr: %s %s\n' "$RESTIC_PASSWORD" "$TEST_SOURCE" >&2
    echo '{"message_type":"status","percent_done":0.5,"message":"private"}'
    printf '{"message_type":"summary","snapshot_id":"%s"}\n' "$TEST_SNAPSHOT"
    if [ "$MODE" = partial ]; then exit 3; fi
    if [ "$MODE" = revoked ]; then chmod 644 "$TEST_PASSWORD_FILE"; fi ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(tool, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(tool)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_REPO", p.Repo)
	t.Setenv("TEST_SOURCE", p.Source)
	t.Setenv("TEST_ID", p.NativeID)
	t.Setenv("TEST_PASSWORD_FILE", filepath.Join(cfg.StateDir, "capture.password"))
	run, err := NewAgentCapture(cfg)
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := json.Marshal(p.NativeID)
	valid := protocol.TaskStartPayload{Op: protocol.CaptureOp, Spec: spec}
	failed := protocol.TaskResultPayload{Outcome: "failed", ExitCode: -1}
	check := func(start protocol.TaskStartPayload, want protocol.TaskResultPayload) {
		t.Helper()
		got := run(t.Context(), "unused", start, func(int, string) { t.Error("unexpected progress") })
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("unexpected protocol result: %+v", got)
		}
	}
	for _, bad := range []protocol.TaskStartPayload{
		{Op: "capture", Spec: spec},
		{Op: protocol.CaptureOp, Spec: spec, Secrets: map[string]string{"password": "override"}},
		{Op: protocol.CaptureOp, Spec: json.RawMessage(`{"source":"/","script":"bad"}`)},
		{Op: protocol.CaptureOp, Spec: json.RawMessage(`"` + strings.Repeat("b", 64) + `"`)},
		{Op: protocol.CaptureOp, Spec: json.RawMessage(string(spec) + ` null`)},
	} {
		check(bad, failed)
	}
	if _, err := os.Stat(tool + ".calls"); !os.IsNotExist(err) {
		t.Fatal("invalid request reached Restic")
	}
	marker := filepath.Join(cfg.StateDir, "capture.busy")
	if err := os.WriteFile(marker, []byte("active"), 0600); err != nil {
		t.Fatal(err)
	}
	check(valid, failed)
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	snap := strings.Repeat("b", 64)
	for _, tc := range []struct {
		mode, id        string
		backup, success bool
	}{
		{"wrong", snap, false, false}, {"revoke", snap, false, false},
		{"changed", snap, true, false}, {"revoked", snap, true, false}, {"partial", snap, true, false},
		{"short", "12345678", true, false}, {"uppercase", strings.ToUpper(snap), true, false},
		{"stale", snap, true, false}, {"success", snap, true, true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Setenv("MODE", tc.mode)
			t.Setenv("TEST_SNAPSHOT", tc.id)
			if err := os.Chmod(os.Getenv("TEST_PASSWORD_FILE"), 0o600); err != nil {
				t.Fatal(err)
			}
			want := failed
			if tc.backup && tc.mode != "partial" {
				want.Outcome = "unknown"
			}
			if tc.success {
				want = protocol.TaskResultPayload{Outcome: "succeeded", Complete: true, SnapshotID: snap}
			}
			check(valid, want)
			if err := os.Remove(tool + ".backed"); (err == nil) != tc.backup {
				t.Fatalf("unexpected backup invocation: %v", err)
			}
		})
	}
	// A path swapped after construction must not be followed, even in the allowlist.
	if err := os.Rename(p.Source, p.Source+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(p.Source+".old", p.Source); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tool + ".calls"); err != nil {
		t.Fatal(err)
	}
	check(valid, failed)
	if _, err := os.Stat(tool + ".calls"); !os.IsNotExist(err) {
		t.Fatal("followed a replaced source path")
	}
}

func TestAgentCaptureRealRestic(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not installed")
	}
	cfg := captureFixture(t)
	p := cfg.Capture
	if err := os.WriteFile(filepath.Join(p.Source, "data"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewResticEngine()
	repo, err := r.InitManaged(t.Context(), p.Repo, "local secret", cfg.WorkDir)
	if err != nil {
		t.Fatal(err)
	}
	p.NativeID = repo.ID
	run, err := NewAgentCapture(cfg)
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := json.Marshal(p.NativeID)
	got := run(t.Context(), "unused", protocol.TaskStartPayload{Op: protocol.CaptureOp, Spec: spec}, nil)
	snaps, err := r.ListSnapshots(t.Context(), p.Repo, "local secret", cfg.WorkDir, true)
	if err != nil || len(snaps) != 1 || !got.Complete || got.Outcome != "succeeded" || got.SnapshotID != snaps[0].ID {
		t.Fatalf("capture result %+v does not match repository (%d snapshots, %v)", got, len(snaps), err)
	}
}
