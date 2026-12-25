package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/api"
	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/protocol"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

const (
	capturePassword = "agent-only-password-canary"
	captureData     = "private-file-content-canary"
	captureKey      = "2c864cf5-6501-42b8-94df-519ae2894372"
)

type captureView struct {
	protocol.CaptureProfile
	ID, State, SnapshotID string
	CreatedAt, FinishedAt int64
}

type capturePanel struct {
	db               *store.DB
	srv              *api.Server
	ts               *httptest.Server
	cfg              agent.Config
	tls              agent.TLSOptions
	csrf, node, path string
	private          []string
}

func remoteCaptureConfig(t *testing.T) agent.Config {
	t.Helper()
	dir := func() string {
		p, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	src, repo := dir(), dir()
	return agent.Config{
		StateDir: dir(), WorkDir: dir(), AllowedSources: []string{src}, AllowedRepos: []string{repo},
		Capture: &protocol.CaptureProfile{Source: src, Repo: repo, NativeID: strings.Repeat("a", 64)},
	}
}

func newCapturePanel(t *testing.T, cfg agent.Config) *capturePanel {
	t.Helper()
	root := t.TempDir() // Only this sibling directory is allowed on the panel.
	db, err := store.Open(t.Context(), filepath.Join(root, "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	v := vault.New(db, filepath.Join(root, "keys", "master.key"))
	a := auth.NewService(db, filepath.Join(root, "setup.token"))
	token, _, err := a.EnsureSetupToken(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	local := agent.Config{StateDir: filepath.Join(root, "state"), WorkDir: filepath.Join(root, "work"),
		AllowedSources: []string{root}, AllowedRepos: []string{root}, AllowedRestores: []string{root}}
	r := engine.NewResticEngine()
	srv := api.NewServer(db, a, v, r, scheduler.NewRunner(db, v, r, local), local, nil)
	ts := httptest.NewTLSServer(srv)
	t.Cleanup(ts.Close)
	ts.Client().Timeout = 10 * time.Second
	ts.Client().Jar, err = cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	p := &capturePanel{db: db, srv: srv, ts: ts, cfg: cfg, tls: agent.TLSOptions{CAFile: filepath.Join(root, "ca.pem")}}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})
	if err := os.WriteFile(p.tls.CAFile, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	var setup struct{ CSRFToken string }
	p.request(t, "POST", "/api/v1/setup", "", map[string]string{
		"setupToken": token, "login": "admin", "password": "AdminPass123!", "vaultMode": "auto",
	}, 201, &setup)
	p.csrf = setup.CSRFToken
	var enrollment struct{ Token string }
	p.request(t, "POST", "/api/v1/nodes/enrollments", "", map[string]string{"nameHint": "capture-host"}, 201, &enrollment)
	id, err := agent.Enroll(t.Context(), ts.URL, enrollment.Token, cfg, p.tls)
	if err != nil {
		t.Fatal(err)
	}
	p.node, p.path = id.DeviceID, "/api/v1/agents/"+id.DeviceID+"/captures"
	p.private = []string{capturePassword, captureData, "capture.password", id.PrivB64, enrollment.Token}
	return p
}

func (p *capturePanel) checkPrivate(t *testing.T, raw []byte) {
	t.Helper()
	for _, secret := range p.private {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatal("agent secret or raw output leaked to panel")
		}
	}
}

// A zero expected status means the exact refusal code is not part of the test.
func (p *capturePanel) request(t *testing.T, method, path, key string, in any, want int, out any) {
	t.Helper()
	var buf bytes.Buffer
	if in != nil {
		if err := json.NewEncoder(&buf).Encode(in); err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), method, p.ts.URL+path, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", p.csrf)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := p.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	p.checkPrivate(t, raw)
	if (want == 0 && resp.StatusCode < 400) || (want != 0 && resp.StatusCode != want) {
		var problem struct{ Code string }
		_ = json.Unmarshal(raw, &problem)
		t.Fatalf("%s %s: HTTP %d (%s), want %d", method, path, resp.StatusCode, problem.Code, want)
	}
	if out != nil {
		d := json.NewDecoder(bytes.NewReader(raw))
		if path == p.path {
			d.DisallowUnknownFields() // No internal session, request key or tool output fields.
		}
		if err := d.Decode(out); err != nil {
			t.Fatal(err)
		}
	}
}

func waitCapture(t *testing.T, timeout time.Duration, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (p *capturePanel) connect(t *testing.T, run agent.TaskExecutor) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	client := agent.NewClient(p.ts.URL, p.cfg, p.tls, run)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = client.Run(ctx)
	}()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatal("agent did not stop")
		}
		waitCapture(t, 5*time.Second, "disconnect", func() bool { return !p.srv.Gateway().IsOnline(p.node) })
	}
	t.Cleanup(stop)
	waitCapture(t, 15*time.Second, "WSS connection", func() bool { return p.srv.Gateway().IsOnline(p.node) })
	return stop
}

func (p *capturePanel) submit(t *testing.T, key string) string {
	t.Helper()
	var v captureView
	p.request(t, "POST", p.path, key, p.cfg.Capture, 202, &v)
	if v.ID == "" || v.State == "" || v.CreatedAt <= 0 || v.CaptureProfile != *p.cfg.Capture {
		t.Fatal("incomplete or mismatched capture response")
	}
	return v.ID
}

func (p *capturePanel) list(t *testing.T) []captureView {
	t.Helper()
	var out struct{ Items []captureView }
	p.request(t, "GET", p.path, "", nil, 200, &out)
	if out.Items == nil {
		t.Fatal("expected an items array")
	}
	return out.Items
}

func (p *capturePanel) finish(t *testing.T, id, state string) string {
	t.Helper()
	var snapshot string
	waitCapture(t, 60*time.Second, id+" "+state, func() bool {
		for _, v := range p.list(t) {
			if v.ID != id || v.FinishedAt == 0 {
				continue
			}
			if v.State != state || v.CreatedAt <= 0 || v.FinishedAt < v.CreatedAt || v.CaptureProfile != *p.cfg.Capture {
				t.Fatalf("unexpected terminal capture %s: state %q, want %q with original profile and timestamps", id, v.State, state)
			}
			snapshot = v.SnapshotID
			return true
		}
		return false
	})
	return snapshot
}

func (p *capturePanel) checkStorage(t *testing.T, count int) {
	t.Helper()
	var n int
	if err := p.db.SQL.QueryRow(`SELECT count(*) FROM remote_captures WHERE node_id=?`, p.node).Scan(&n); err != nil || n != count {
		t.Fatalf("remote captures: %d, want %d (%v)", n, count, err)
	}
	if err := p.db.SQL.QueryRow(`SELECT count(*) FROM nodes WHERE is_local=1`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("unexpected local node registration: %d (%v)", n, err)
	}
	for _, table := range []string{"repositories", "credentials", "flows", "flow_runs", "step_runs", "attempts", "attempt_logs", "batches", "replicas", "repo_holds"} {
		if err := p.db.SQL.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("unexpected local %s rows: %d (%v)", table, n, err)
		}
	}
	var records string
	if err := p.db.SQL.QueryRow(`SELECT group_concat(data) FROM (
		SELECT capabilities_json AS data FROM nodes UNION ALL SELECT payload_json FROM events
		UNION ALL SELECT action || resource || decision FROM audit)`).Scan(&records); err != nil {
		t.Fatal(err)
	}
	p.checkPrivate(t, []byte(records))
}

func TestRemoteCaptureRestic(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not installed")
	}
	cfg := remoteCaptureConfig(t)
	passwordFile := filepath.Join(cfg.StateDir, "capture.password")
	if err := os.WriteFile(passwordFile, []byte(capturePassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const file = "only-on-agent.txt"
	if err := os.WriteFile(filepath.Join(cfg.Capture.Source, file), []byte(captureData), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, repo, cache := t.Context(), cfg.Capture.Repo, cfg.WorkDir
	r := engine.NewResticEngine()
	info, err := r.InitManaged(ctx, repo, capturePassword, cache)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Capture.NativeID = info.ID
	run, err := engine.NewAgentCapture(cfg)
	if err != nil || run == nil {
		t.Fatalf("NewAgentCapture: %v", err)
	}
	p := newCapturePanel(t, cfg)
	p.connect(t, run)
	id := p.submit(t, captureKey)
	snapshot := p.finish(t, id, "succeeded")
	if p.submit(t, captureKey) != id {
		t.Fatal("completed capture was redispatched")
	}

	// The agent must re-read the local password, not use a cached or panel credential.
	if err := os.WriteFile(passwordFile, []byte("wrong-"+capturePassword), 0o600); err != nil {
		t.Fatal(err)
	}
	failed := p.submit(t, "2245885b-2848-4606-85bc-18647201f35d")
	if failed == id || p.finish(t, failed, "failed") != "" {
		t.Fatal("bad password yielded a snapshot")
	}
	p.checkStorage(t, 2)
	snaps, err := r.ListSnapshots(ctx, repo, capturePassword, cache, true)
	if err != nil || len(snaps) != 1 || snapshot != snaps[0].ID {
		t.Fatalf("expected only the reported snapshot, got %d (%v)", len(snaps), err)
	}
	// Ask Restic for the stored path (drive letters differ across platforms).
	page, err := r.ListSnapshotEntries(ctx, repo, capturePassword, cache, snapshot, "/", 0, 200, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range page.Items {
		if entry.Name == file && entry.Type == "file" {
			var got bytes.Buffer
			if err := r.StreamSnapshotFile(ctx, repo, capturePassword, cache, snapshot, entry.Path, true, &got); err != nil || got.String() != captureData {
				t.Fatalf("restic dump did not return the original file: %v", err)
			}
			return
		}
	}
	t.Fatal("source file absent from reported snapshot")
}

func TestRemoteCaptureGuardsAndReconcile(t *testing.T) {
	cfg := remoteCaptureConfig(t)
	p := newCapturePanel(t, cfg)
	profile := *cfg.Capture
	var calls atomic.Int32
	snapshot := strings.Repeat("b", 64)
	run := func(ctx context.Context, _ string, _ protocol.TaskStartPayload, emit func(int, string)) protocol.TaskResultPayload {
		calls.Add(1)
		emit(1, capturePassword)
		<-ctx.Done() // Finish only after the session can no longer send the result.
		return protocol.TaskResultPayload{Outcome: "succeeded", Complete: true, SnapshotID: snapshot}
	}
	key := 0
	reject := func(body any) {
		t.Helper()
		key++
		p.request(t, "POST", p.path, fmt.Sprintf("10532a85-2b25-4bb0-9df8-%012x", key), body, 0, nil)
	}
	reject(profile) // enrolled but offline
	stop := p.connect(t, run)
	p.request(t, "POST", p.path, "", profile, 0, nil)
	p.request(t, "POST", p.path, "invalid", profile, 0, nil)
	wrongSource, wrongRepo, wrongID := profile, profile, profile
	wrongSource.Source, wrongRepo.Repo, wrongID.NativeID = cfg.WorkDir, cfg.WorkDir, strings.Repeat("c", 64)
	reject(wrongSource)
	reject(wrongRepo)
	reject(wrongID)
	reject(map[string]string{"source": profile.Source, "repo": profile.Repo, "nativeId": "not-a-repo-id"})
	reject(map[string]string{"source": profile.Source, "repo": profile.Repo, "nativeId": profile.NativeID, "password": capturePassword})
	p.request(t, "POST", "/api/v1/system/pause", "", struct{}{}, 200, nil)
	reject(profile)
	p.request(t, "POST", "/api/v1/system/resume", "", nil, 200, nil)
	p.request(t, "POST", "/api/v1/vault/lock", "", nil, 200, nil)
	reject(profile)
	p.request(t, "POST", "/api/v1/vault/unlock", "", struct{}{}, 200, nil)
	if len(p.list(t)) != 0 || calls.Load() != 0 {
		t.Fatal("refused capture was recorded or executed")
	}

	id := p.submit(t, captureKey)
	waitCapture(t, 5*time.Second, "executor start", func() bool { return calls.Load() > 0 })
	var replay struct {
		Items     []captureView
		MatchedID string
	}
	p.request(t, "GET", p.path, captureKey, nil, 200, &replay)
	if replay.MatchedID != id {
		t.Fatal("lost submission could not be resolved by key")
	}
	if p.submit(t, captureKey) != id {
		t.Fatal("in-flight replay changed capture ID")
	}
	reject(profile) // different key, same busy target
	stop()

	// Withhold the finished journal for one connection. Online is not proof
	// that the old attempt stopped, so a new key must still be blocked.
	journal := filepath.Join(cfg.StateDir, "journal")
	if err := os.Rename(journal, journal+".held"); err != nil {
		t.Fatal(err)
	}
	stop = p.connect(t, run)
	if items := p.list(t); len(items) != 1 || items[0].ID != id || items[0].FinishedAt != 0 || items[0].SnapshotID != "" {
		t.Fatal("unconfirmed capture disappeared or finished before reconciliation")
	}
	reject(profile)
	stop()
	if err := os.Rename(journal+".held", journal); err != nil {
		t.Fatal(err)
	}
	p.connect(t, run)
	if p.finish(t, id, "succeeded") != snapshot || calls.Load() != 1 {
		t.Fatal("journal reconciliation lost the result or reran the capture")
	}
	// Check conflicts with the busy lock released, not just during dispatch.
	p.request(t, "POST", p.path, captureKey, wrongID, 409, nil)
	p.request(t, "POST", "/api/v1/nodes/"+p.node+"/revoke", "", nil, 200, nil)
	reject(profile)
	p.checkStorage(t, 1)
}
