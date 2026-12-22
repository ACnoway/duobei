package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func TestP2RemoteAgentWSSEnrollRevokeLayoutWebhookAndRcloneRefresh(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	db, err := store.Open(ctx, filepath.Join(root, "server.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	v := vault.New(db, filepath.Join(root, "keys", "master.key"))
	authSvc := auth.NewService(db, filepath.Join(root, "setup.token"))
	setupTok, _, _ := authSvc.EnsureSetupToken(ctx)

	agentCfg := agent.Config{
		StateDir:        filepath.Join(root, "local-agent"),
		WorkDir:         filepath.Join(root, "work"),
		AllowedSources:  []string{root},
		AllowedRepos:    []string{root},
		AllowedRestores: []string{root},
	}
	resticEng := engine.NewResticEngine()
	runner := scheduler.NewRunner(db, v, resticEng, agentCfg)
	apiSrv := api.NewServer(db, authSvc, v, resticEng, runner, agentCfg, nil)

	ts := httptest.NewServer(apiSrv)
	defer ts.Close()

	var cookie *http.Cookie
	var csrf string
	callAPI := func(method, path string, body any, headers map[string]string) (*http.Response, []byte) {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, _ := http.NewRequest(method, ts.URL+path, &buf)
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		for k, val := range headers {
			req.Header.Set(k, val)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp, out.Bytes()
	}

	// 1. Setup admin
	resp, raw := callAPI("POST", "/api/v1/setup", map[string]any{
		"setupToken": setupTok, "login": "admin", "password": "AdminPass123!", "vaultMode": "auto",
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup failed: %d %s", resp.StatusCode, string(raw))
	}
	for _, c := range resp.Cookies() {
		if c.Name == "duobei_session" {
			cookie = c
		}
	}
	var setupOut map[string]any
	_ = json.Unmarshal(raw, &setupOut)
	csrf, _ = setupOut["csrfToken"].(string)

	// 2. Create one-time enrollment token & enroll remote Agent A (no inbound port needed)
	resp, raw = callAPI("POST", "/api/v1/nodes/enrollments", map[string]any{"nameHint": "vps-a"}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create enrollment failed: %d %s", resp.StatusCode, string(raw))
	}
	var enr struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	_ = json.Unmarshal(raw, &enr)

	status := func(method, id, want, node string) {
		t.Helper()
		resp, body := callAPI(method, "/api/v1/nodes/enrollments/"+id, nil, nil)
		var progress struct{ State, NodeID string }
		if resp.StatusCode != 200 || json.Unmarshal(body, &progress) != nil || progress.State != want || progress.NodeID != node || bytes.Contains(body, []byte("token")) || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected pairing status, want %s: HTTP %d, got %q", want, resp.StatusCode, progress.State)
		}
	}
	status("GET", enr.ID, "pending", "")
	_, second := callAPI("POST", "/api/v1/nodes/enrollments", map[string]any{}, nil)
	var other struct{ ID, Token string }
	if err := json.Unmarshal(second, &other); err != nil {
		t.Fatal(err)
	}
	status("DELETE", other.ID, "cancelled", "")
	status("GET", other.ID, "cancelled", "")
	if _, err := agent.Enroll(ctx, ts.URL, other.Token, agent.Config{StateDir: filepath.Join(root, "cancelled")}, agent.TLSOptions{}); err == nil {
		t.Fatal("cancelled code allowed registration")
	}
	remoteAgentCfg := agent.Config{StateDir: filepath.Join(root, "remote-a"), WorkDir: filepath.Join(root, "remote-a-work"), Name: "container-hostname"}
	idA, err := agent.Enroll(ctx, ts.URL, enr.Token, remoteAgentCfg, agent.TLSOptions{})
	if err != nil || idA.DeviceID == "" {
		t.Fatalf("remote agent enroll failed: %v", err)
	}

	status("GET", enr.ID, "registered", idA.DeviceID)
	status("DELETE", enr.ID, "registered", idA.DeviceID)
	var deviceName string
	if err := db.SQL.QueryRow(`SELECT name FROM nodes WHERE id=?`, idA.DeviceID).Scan(&deviceName); err != nil || deviceName != "vps-a" {
		t.Fatalf("owner's device name not applied: %q, err=%v", deviceName, err)
	}

	// Reusing the SAME token with a DIFFERENT device key must fail
	rogueCfg := agent.Config{StateDir: filepath.Join(root, "rogue"), WorkDir: filepath.Join(root, "rogue-work")}
	if _, err := agent.Enroll(ctx, ts.URL, enr.Token, rogueCfg, agent.TLSOptions{}); err == nil {
		t.Fatalf("expected replay enrollment with different public key to fail")
	}

	// 3. Connect remote Agent A via outbound WSS and verify online + remote task dispatch
	var executedCount int32
	agentClient := agent.NewClient(ts.URL, remoteAgentCfg, agent.TLSOptions{}, func(ctx context.Context, attemptID string, start protocol.TaskStartPayload, emit func(seq int, msg string)) protocol.TaskResultPayload {
		atomic.AddInt32(&executedCount, 1)
		emit(1, "remote task running")
		return protocol.TaskResultPayload{Outcome: "succeeded", ExitCode: 0, Complete: true, SafeMessage: "ok"}
	})
	agentCtx, stopAgent := context.WithCancel(ctx)
	defer stopAgent()
	go func() { _ = agentClient.Run(agentCtx) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !apiSrv.Gateway().IsOnline(idA.DeviceID) {
		time.Sleep(50 * time.Millisecond)
	}
	if !apiSrv.Gateway().IsOnline(idA.DeviceID) {
		t.Fatalf("remote agent A did not come online over WSS")
	}

	status("GET", enr.ID, "online", idA.DeviceID)

	// 4. Revoke Agent A and verify immediate disconnect
	resp, raw = callAPI("POST", "/api/v1/nodes/"+idA.DeviceID+"/revoke", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke failed: %d %s", resp.StatusCode, string(raw))
	}
	time.Sleep(150 * time.Millisecond)
	if apiSrv.Gateway().IsOnline(idA.DeviceID) {
		t.Fatalf("revoked node should be disconnected immediately")
	}
	stopAgent()
	status("GET", enr.ID, "revoked", idA.DeviceID)
	if _, err := agent.Enroll(ctx, ts.URL, enr.Token, remoteAgentCfg, agent.TLSOptions{}); err == nil {
		t.Fatal("replayed enrollment for a revoked device")
	}

	// 5. Independent flow layout save MUST NOT bump flow_versions.rev, and enforces If-Match 412
	_, _ = callAPI("POST", "/api/v1/nodes/local", nil, nil)
	resp, raw = callAPI("GET", "/api/v1/nodes", nil, nil)
	var nodeList struct {
		Items []struct {
			ID      string `json:"id"`
			IsLocal bool   `json:"isLocal"`
		} `json:"items"`
	}
	_ = json.Unmarshal(raw, &nodeList)
	var localNodeID string
	for _, n := range nodeList.Items {
		if n.IsLocal {
			localNodeID = n.ID
		}
	}
	repoPath := filepath.Join(root, "repo-p2")
	resp, raw = callAPI("POST", "/api/v1/repositories", map[string]any{"name": "p2repo", "locator": repoPath, "password": "p2-password-123"}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create repo failed: %d %s", resp.StatusCode, string(raw))
	}
	var repoOut store.Repository
	_ = json.Unmarshal(raw, &repoOut)

	resp, raw = callAPI("POST", "/api/v1/flows", map[string]any{
		"name": "DualViewFlow",
		"steps": []map[string]any{{
			"id": "capture", "op": "capture", "runnerId": localNodeID, "targetId": repoOut.ID,
			"config":   map[string]any{"paths": []string{root}},
			"schedule": map[string]any{"trigger": "cron", "expr": "0 1 * * *"},
		}},
	}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create flow failed: %d %s", resp.StatusCode, string(raw))
	}
	var fOut struct {
		Flow store.Flow `json:"flow"`
		Rev  int        `json:"rev"`
	}
	_ = json.Unmarshal(raw, &fOut)

	resp, raw = callAPI("PUT", "/api/v1/flows/"+fOut.Flow.ID+"/layout", map[string]any{
		"layout": map[string]any{"positions": map[string]any{"capture": map[string]int{"x": 200, "y": 150}}},
	}, map[string]string{"If-Match": `"l0"`})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put layout failed: %d %s", resp.StatusCode, string(raw))
	}
	// Stale If-Match returns 412
	resp, _ = callAPI("PUT", "/api/v1/flows/"+fOut.Flow.ID+"/layout", map[string]any{"layout": map[string]any{}}, map[string]string{"If-Match": `"l0"`})
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("expected 412 on stale layout If-Match, got %d", resp.StatusCode)
	}
	// Verify flow active rev remained 1!
	_, raw = callAPI("GET", "/api/v1/flows/"+fOut.Flow.ID, nil, nil)
	var fCheck struct {
		Rev int `json:"rev"`
	}
	_ = json.Unmarshal(raw, &fCheck)
	if fCheck.Rev != 1 {
		t.Fatalf("moving layout must not bump flow rev, got %d", fCheck.Rev)
	}

	// 6. Webhook alert delivery
	t.Setenv("DUOBEI_OUTBOUND_ALLOW_CIDRS", "127.0.0.1/32")
	var webhookHits int32
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&webhookHits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()
	resp, _ = callAPI("POST", "/api/v1/notifications", map[string]any{"name": "test-wh", "targetUrl": whSrv.URL}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create webhook failed: %d", resp.StatusCode)
	}
	resp, _ = callAPI("POST", "/api/v1/notifications/tests", nil, nil)
	if resp.StatusCode != http.StatusOK || atomic.LoadInt32(&webhookHits) != 1 {
		t.Fatalf("expected 1 webhook delivery, status=%d hits=%d", resp.StatusCode, webhookHits)
	}

	// 7. Rclone token refresh manager writes refreshed token and cleans up memory file
	trm := engine.NewTokenRefreshManager()
	var savedConfig string
	var leakedPath string
	refreshed, err := trm.RunWithWritableRcloneConfig(ctx, "crd_rclone_1", []byte("[od]\ntoken=old\n"), func(ctx context.Context, cfgPath string) error {
		leakedPath = cfgPath
		return os.WriteFile(cfgPath, []byte("[od]\ntoken=new-refreshed\n"), 0o600)
	}, func(ctx context.Context, updated []byte) error {
		savedConfig = string(updated)
		return nil
	})
	if err != nil || !refreshed || savedConfig != "[od]\ntoken=new-refreshed\n" {
		t.Fatalf("rclone refresh failed: refreshed=%v err=%v saved=%q", refreshed, err, savedConfig)
	}
	if _, statErr := os.Stat(leakedPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected temporary rclone config to be cleaned up: %s", leakedPath)
	}
}
