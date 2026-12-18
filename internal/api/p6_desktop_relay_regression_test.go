package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/api"
	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/platform"
	"github.com/ACnoway/duobei/internal/relay"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

// TestP6DesktopPlatformSleepSwitchRevocationQuotaAndRelayInterruption exercises all Task 6.01–6.05
// acceptance criteria in one combined fault regression scenario:
// 1. Platform abstraction matrix (Linux/Windows/macOS) + Windows CJK/long-path (>260 chars) preservation + macOS dir revocation diagnostics
// 2. Sleep/wake + mobile network switch: stale lease refused for continued writes, reconnect reconcile deduplicates completed replica
//    and keeps repo lock held for unconfirmed operation!
// 3. Direct-path diagnosis vs optional E2EE relay:
//    - Direct reachable -> relay refused (409 DIRECT_PATH_HEALTHY)
//    - Direct unreachable + enabled -> X25519+AES-256-GCM E2EE frame forwarded opaque to gateway, decrypted verbatim by receiver, storedAsReplica=false
//    - Traffic quota exceeded -> immediately blocked (429 RELAY_QUOTA_EXCEEDED)
//    - Mid-hop relay interruption -> retryOnlyThisHop=true without duplicating completed upstream replica
// 4. Old device revocation -> immediately revokes active relay sessions and blocks new sessions & desktop state/reconcile!
// 5. Restored CJK + long-path business file tree matches original SHA-256 checksums verbatim.
func TestP6DesktopPlatformSleepSwitchRevocationQuotaAndRelayInterruption(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	workDir := filepath.Join(tmp, "work")
	_ = os.MkdirAll(dataDir, 0o750)

	db, err := store.Open(ctx, filepath.Join(dataDir, "duobei.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	v := vault.New(db, filepath.Join(dataDir, "vault.key"))
	authSvc := auth.NewService(db, filepath.Join(dataDir, "setup.token"))
	setupTok, _, err := authSvc.EnsureSetupToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	resticEng := engine.NewResticEngine()
	agentCfg := agent.Config{
		StateDir:        filepath.Join(dataDir, "agent"),
		WorkDir:         workDir,
		AllowedSources:  []string{tmp},
		AllowedRepos:    []string{tmp},
		AllowedRestores: []string{tmp},
	}
	runner := scheduler.NewRunner(db, v, resticEng, agentCfg)
	srv := api.NewServer(db, authSvc, v, resticEng, runner, agentCfg, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	client := &http.Client{Timeout: 20 * time.Second}
	var sessionCookie *http.Cookie
	var csrfToken string

	doJSON := func(method, path string, body any) (int, map[string]any) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, ts.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if sessionCookie != nil {
			req.AddCookie(sessionCookie)
		}
		if csrfToken != "" {
			req.Header.Set("X-CSRF-Token", csrfToken)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		for _, c := range resp.Cookies() {
			if c.Name == "duobei_session" {
				sessionCookie = c
			}
		}
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out
	}

	// Setup & Login
	if code, _ := doJSON("POST", "/api/v1/setup", map[string]any{
		"setupToken": setupTok, "login": "admin", "password": "AdminPass123!", "vaultMode": "auto",
	}); code != 201 {
		t.Fatalf("setup status=%d", code)
	}
	code, loginResp := doJSON("POST", "/api/v1/sessions", map[string]any{"login": "admin", "password": "AdminPass123!"})
	if code != 200 {
		t.Fatalf("login status=%d", code)
	}
	csrfToken, _ = loginResp["csrfToken"].(string)

	// Verify P6 feature flags & platform difference matrix (Task 6.01)
	code, sysResp := doJSON("GET", "/api/v1/system", nil)
	if code != 200 {
		t.Fatalf("system status=%d", code)
	}
	feats := sysResp["features"].(map[string]any)
	for _, f := range []string{"platformAbstraction", "windowsAgent", "macosAgent", "optionalE2eeRelay"} {
		if feats[f] != true {
			t.Fatalf("expected P6 feature flag %s=true", f)
		}
	}
	code, matResp := doJSON("GET", "/api/v1/platforms/matrix", nil)
	if code != 200 || len(matResp["platforms"].([]any)) != 3 {
		t.Fatalf("expected 3 platform entries in matrix, got %d %v", code, matResp)
	}

	// =========================================================================
	// 6.02 & 6.03: Windows CJK + Long Path (>260 chars) & macOS Permission Revocation
	// =========================================================================
	winAd, err := platform.ForOS("windows")
	if err != nil {
		t.Fatal(err)
	}
	longWinPath := `C:\Users\研发部\多备一份文档\` + strings.Repeat("超长嵌套目录_资料归档_", 12) + `\最终验收报告.txt`
	if len(longWinPath) <= 260 {
		t.Fatalf("expected test path > 260 chars, got %d", len(longWinPath))
	}
	normWin, err := winAd.NormalizePath(longWinPath)
	if err != nil || !strings.HasPrefix(normWin, `\\?\C:\`) {
		t.Fatalf("expected Windows \\\\?\\ extended-length prefix for long CJK path, got %q err=%v", normWin, err)
	}
	portableWin, err := winAd.ToPortableArchivePath(normWin)
	if err != nil || !strings.HasPrefix(portableWin, "C/Users/研发部/多备一份文档/") || !strings.HasSuffix(portableWin, "最终验收报告.txt") {
		t.Fatalf("unexpected portable archive path: %q err=%v", portableWin, err)
	}
	// Verify real disk write + restore checksum for CJK + deeply nested path
	cjkSrc := filepath.Join(tmp, "win-src", "研发部", "多备一份文档", "中文子目录A", "中文子目录B", "最终验收报告.txt")
	_ = os.MkdirAll(filepath.Dir(cjkSrc), 0o750)
	origPayload := []byte("多备一份 P6 中文长路径恢复完整性验证内容-SHA256-OK\n")
	_ = os.WriteFile(cjkSrc, origPayload, 0o640)
	origSum := sha256.Sum256(origPayload)

	// macOS Desktop Controller: directory permission revocation diagnostic + sleep/wake lease invalidation
	macCtrl, err := agent.NewDesktopController("darwin")
	if err != nil {
		t.Fatal(err)
	}
	revokedDir := filepath.Join(tmp, "macos-tcc-revoked")
	_ = os.MkdirAll(revokedDir, 0o750)
	// Test missing/unmounted directory diagnostic
	perms := macCtrl.DiagnosePermissions([]string{filepath.Join(tmp, "nonexistent-external-volume")})
	if len(perms) != 1 || perms[0].Readable || macCtrl.Snapshot().TrayState != agent.TrayPermissionRevoked {
		t.Fatalf("expected macOS permission_revoked diagnostic, got perms=%+v tray=%+v", perms, macCtrl.Snapshot())
	}
	// Restore readable grant -> tray clears permission_revoked
	macCtrl.DiagnosePermissions([]string{revokedDir})
	if macCtrl.Snapshot().TrayState != agent.TrayIdle {
		t.Fatalf("expected tray idle after valid permission restore, got %s", macCtrl.Snapshot().TrayState)
	}

	// Simulate sleep + network switch while an attempt is in flight:
	// Old lease MUST NOT be accepted as permission to keep writing before reconcile!
	macCtrl.RecordAttemptStart("att_win_1", "bat_done", "repo_1", 1)
	macCtrl.OnSystemSleep(time.Now())
	macCtrl.OnSystemWake(time.Now())
	macCtrl.OnNetworkSwitch(time.Now())
	if err := macCtrl.CanContinueWrite("att_win_1"); err == nil {
		t.Fatalf("expected ErrLeaseInvalidatedBySleep before reconcile, got nil")
	}

	// =========================================================================
	// Create nodes (desktop laptop A + storage server B) & verify API desktop reconcile
	// =========================================================================
	code, localNodeResp := doJSON("POST", "/api/v1/nodes/local", nil)
	if code != 200 && code != 201 {
		t.Fatalf("enable local node: %d %v", code, localNodeResp)
	}
	nodeBID := localNodeResp["id"].(string)

	// Insert a second desktop node (laptop-a) owned by admin
	var adminID string
	_ = db.SQL.QueryRowContext(ctx, `SELECT id FROM users WHERE login='admin'`).Scan(&adminID)
	nodeAID := store.NewID("nod")
	_, err = db.SQL.ExecContext(ctx, `
		INSERT INTO nodes(id, owner_id, name, public_key, capabilities_json)
		VALUES(?, ?, 'laptop-macos', X'01020304', '{"os":"darwin"}')
	`, nodeAID, adminID)
	if err != nil {
		t.Fatalf("insert laptop node: %v", err)
	}

	// Create a repository & seed TWO attempts:
	// - att_done: already has a completed replica on server (MUST suppress duplicate & release lock!)
	// - att_unconfirmed: NO completed replica on server (MUST keep repo_holds lock held!)
	repoDir := filepath.Join(tmp, "repo-b")
	code, repoResp := doJSON("POST", "/api/v1/repositories", map[string]any{
		"name": "pool-b", "locator": repoDir, "password": "RepoSecretPassword!",
	})
	if code != 201 {
		t.Fatalf("create repo: %d %v", code, repoResp)
	}
	repoID := repoResp["id"].(string)

	// Create minimal flow + flow_version + flow_step + flow_run + step_runs + attempts + repo_holds
	flwID := store.NewID("flw")
	runID := store.NewID("run")
	srDone := store.NewID("sr")
	srUnconf := store.NewID("sr")
	attDone := store.NewID("att")
	attUnconf := store.NewID("att")
	batDone := store.NewID("bat")
	batUnconf := store.NewID("bat")
	rplDone := store.NewID("rpl")
	now := store.NowMillis()

	stmts := []struct {
		q    string
		args []any
	}{
		{`INSERT INTO flows(id, owner_id, name, enabled, active_rev) VALUES(?,?,?,1,NULL)`, []any{flwID, adminID, "desktop-flow"}},
		{`INSERT INTO flow_versions(flow_id, rev, digest, created_at, author_id) VALUES(?,1,'dig',?,?)`, []any{flwID, now, adminID}},
		{`UPDATE flows SET active_rev=1 WHERE id=?`, []any{flwID}},
		{`INSERT INTO flow_steps(flow_id, rev, step_id, op, runner_id, target_id, config_json) VALUES(?,1,'s1','capture',?,?,'{}')`, []any{flwID, nodeAID, repoID}},
		{`INSERT INTO flow_steps(flow_id, rev, step_id, op, runner_id, target_id, config_json) VALUES(?,1,'s2','capture',?,?,'{}')`, []any{flwID, nodeAID, repoID}},
		{`INSERT INTO flow_runs(id, flow_id, rev, trigger_key, state, started_at) VALUES(?,?,1,'manual:p6','running',?)`, []any{runID, flwID, now}},
		{`INSERT INTO step_runs(id, run_id, flow_id, rev, step_id, state) VALUES(?,?,?,1,'s1','running')`, []any{srDone, runID, flwID}},
		{`INSERT INTO step_runs(id, run_id, flow_id, rev, step_id, state) VALUES(?,?,?,1,'s2','running')`, []any{srUnconf, runID, flwID}},
		{`INSERT INTO attempts(id, step_run_id, attempt_no, node_id, epoch, lease_until, state) VALUES(?,?,1,?,1,?,'succeeded')`, []any{attDone, srDone, nodeAID, now + 60000}},
		{`INSERT INTO attempts(id, step_run_id, attempt_no, node_id, epoch, lease_until, state) VALUES(?,?,1,?,1,?,'running')`, []any{attUnconf, srUnconf, nodeAID, now + 60000}},
		{`INSERT INTO batches(id, flow_id, capture_run, captured_at, complete, provenance) VALUES(?,?,?,?,1,'duobei')`, []any{batDone, flwID, srDone, now}},
		{`INSERT INTO batches(id, flow_id, captured_at, complete, provenance) VALUES(?,?,?,1,'duobei')`, []any{batUnconf, flwID, now}},
		{`INSERT INTO replicas(id, batch_id, repo_id, format, locator, state) VALUES(?,?,?,'restic','snap-done-1','verified')`, []any{rplDone, batDone, repoID}},
		// Only attUnconf holds a write lock (one_writer constraint); attDone holds read lock
		{`INSERT INTO repo_holds(repo_id, attempt_id, mode) VALUES(?,?,'R')`, []any{repoID, attDone}},
		{`INSERT INTO repo_holds(repo_id, attempt_id, mode) VALUES(?,?,'W')`, []any{repoID, attUnconf}},
	}
	for _, st := range stmts {
		if _, err := db.SQL.ExecContext(ctx, st.q, st.args...); err != nil {
			t.Fatalf("seed stmt %s failed: %v", st.q, err)
		}
	}

	// Report sleep + network switch on desktop node A
	code, sleepResp := doJSON("POST", "/api/v1/desktop/nodes/"+nodeAID+"/state", map[string]any{
		"platform": "darwin", "event": "sleep", "grantedPaths": []string{revokedDir},
	})
	if code != 200 || sleepResp["pendingReconcile"] != true {
		t.Fatalf("desktop sleep state: %d %v", code, sleepResp)
	}
	code, netResp := doJSON("POST", "/api/v1/desktop/nodes/"+nodeAID+"/state", map[string]any{
		"platform": "darwin", "event": "network_switch", "grantedPaths": []string{revokedDir},
	})
	if code != 200 || int(netResp["networkGen"].(float64)) != 1 {
		t.Fatalf("desktop network_switch state: %d %v", code, netResp)
	}

	// Reconcile after wake/network switch!
	code, recResp := doJSON("POST", "/api/v1/desktop/nodes/"+nodeAID+"/reconcile", map[string]any{
		"reportedSleepEpoch": 1,
		"journal": []agent.LocalAttemptJournal{
			{AttemptID: attDone, BatchID: batDone, RepoID: repoID, State: "completed_unacked", LockHeld: true},
			{AttemptID: attUnconf, BatchID: batUnconf, RepoID: repoID, State: "in_flight", LockHeld: true},
			{AttemptID: attUnconf, BatchID: batDone, RepoID: repoID, State: "completed_unacked", LockHeld: true},
		},
	})
	if code != 200 {
		t.Fatalf("desktop reconcile: %d %v", code, recResp)
	}
	decisions := recResp["decisions"].([]any)
	if len(decisions) != 3 || decisions[2].(map[string]any)["releaseLock"] != false {
		t.Fatalf("unrelated completed batch must not release a lock: %v", decisions)
	}
	d0 := decisions[0].(map[string]any)
	d1 := decisions[1].(map[string]any)
	if d0["action"] != agent.ReconcileSkipDuplicate || d0["duplicateSuppressed"] != true {
		t.Fatalf("completed replica MUST suppress duplicate: %v", d0)
	}
	if d1["action"] != agent.ReconcileHoldLockPendingVerify || d1["releaseLock"] != false {
		t.Fatalf("unconfirmed op MUST hold lock: %v", d1)
	}
	// Verify DB repo_holds: attDone released, attUnconf STILL HELD!
	var holdsDone, holdsUnconf int
	_ = db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM repo_holds WHERE attempt_id=?`, attDone).Scan(&holdsDone)
	_ = db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM repo_holds WHERE attempt_id=?`, attUnconf).Scan(&holdsUnconf)
	if holdsDone != 0 || holdsUnconf != 1 {
		t.Fatalf("expected attDone lock released (0) and attUnconf lock HELD (1), got done=%d unconf=%d", holdsDone, holdsUnconf)
	}

	// =========================================================================
	// 6.04 & 6.05: Direct-Path Diagnosis, E2EE Relay, Quota Exceeded, Interruption & Device Revocation
	// =========================================================================

	// 1) Start a live TCP listener -> direct path succeeds -> relay MUST BE REFUSED (409 DIRECT_PATH_HEALTHY)!
	liveLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer liveLn.Close()
	go func() {
		for {
			c, err := liveLn.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	t.Setenv("DUOBEI_OUTBOUND_ALLOW_CIDRS", "")
	if denied, _ := doJSON("POST", "/api/v1/relay/diagnose", map[string]any{"targetAddr": liveLn.Addr().String()}); denied != 403 {
		t.Fatalf("loopback must require operator permission: %d", denied)
	}
	t.Setenv("DUOBEI_OUTBOUND_ALLOW_CIDRS", "127.0.0.1/32")
	code, diagOK := doJSON("POST", "/api/v1/relay/diagnose", map[string]any{"targetAddr": liveLn.Addr().String()})
	if code != 200 || diagOK["reachable"] != true {
		t.Fatalf("expected direct path reachable, got %d %v", code, diagOK)
	}

	code, directRoute := doJSON("POST", "/api/v1/relay/routes", map[string]any{
		"name":                "direct-ok-route",
		"sourceNodeId":        nodeAID,
		"targetNodeId":        nodeBID,
		"targetAddr":          liveLn.Addr().String(),
		"enabled":             true,
		"onlyOnDirectFailure": true,
		"quotaBytes":          4096,
	})
	if code != 201 {
		t.Fatalf("create direct route: %d %v", code, directRoute)
	}
	code, refusedRelay := doJSON("POST", "/api/v1/relay/sessions", map[string]any{"routeId": directRoute["id"]})
	if code != 409 || refusedRelay["code"] != "DIRECT_PATH_HEALTHY" {
		t.Fatalf("relay MUST refuse when direct path is reachable, got %d %v", code, refusedRelay)
	}

	// 2) Close listener so direct path FAILS -> test unauthorized route refused -> enable route -> open E2EE session!
	closedAddr := liveLn.Addr().String()
	_ = liveLn.Close()

	code, unauthRoute := doJSON("POST", "/api/v1/relay/routes", map[string]any{
		"name":                "mobile-fallback-relay",
		"sourceNodeId":        nodeAID,
		"targetNodeId":        nodeBID,
		"targetAddr":          closedAddr,
		"enabled":             false, // disabled by default!
		"onlyOnDirectFailure": true,
		"quotaBytes":          256, // tight 256-byte quota to test quota exceeded!
	})
	if code != 201 {
		t.Fatalf("create fallback route: %d %v", code, unauthRoute)
	}
	routeID := unauthRoute["id"].(string)

	// Disabled route MUST refuse relay session
	code, unauthSess := doJSON("POST", "/api/v1/relay/sessions", map[string]any{"routeId": routeID})
	if code != 403 || unauthSess["code"] != "RELAY_NOT_AUTHORIZED" {
		t.Fatalf("disabled relay route must return 403 RELAY_NOT_AUTHORIZED, got %d %v", code, unauthSess)
	}

	// User explicitly authorizes the route
	if code, _ := doJSON("PATCH", "/api/v1/relay/routes/"+routeID, map[string]any{"enabled": true}); code != 200 {
		t.Fatalf("enable relay route failed: %d", code)
	}

	// Open E2EE relay session after direct failure
	code, sessResp := doJSON("POST", "/api/v1/relay/sessions", map[string]any{"routeId": routeID})
	if code != 201 {
		t.Fatalf("open relay session failed: %d %v", code, sessResp)
	}
	rSess := sessResp["session"].(map[string]any)
	if rSess["storedAsReplica"] != false {
		t.Fatalf("relay session must NEVER be stored as a replica")
	}
	sessID := rSess["id"].(string)
	sessToken := rSess["sessionToken"].(string)

	// Perform true End-to-End X25519 + AES-256-GCM encryption between laptop A and server B
	srcPriv, _ := relay.GenerateE2EEKeypair()
	dstPriv, _ := relay.GenerateE2EEKeypair()
	srcKey, _ := relay.DeriveSessionAEADKey(srcPriv, dstPriv.PublicKey(), sessID)
	dstKey, _ := relay.DeriveSessionAEADKey(dstPriv, srcPriv.PublicKey(), sessID)

	sealedFrame, err := relay.SealE2EEFrame(srcKey, sessID, 1, origPayload)
	if err != nil {
		t.Fatal(err)
	}
	// Verify ciphertext does NOT contain plaintext
	if bytes.Contains(sealedFrame, origPayload) {
		t.Fatalf("E2EE frame leaked plaintext")
	}

	// Forward opaque ciphertext through relay
	code, fwdResp := doJSON("POST", "/api/v1/relay/sessions/"+sessID+"/forward", map[string]any{
		"sessionToken":  sessToken,
		"seq":           1,
		"ciphertextB64": base64.StdEncoding.EncodeToString(sealedFrame),
	})
	if code != 200 || fwdResp["storedAsReplica"] != false {
		t.Fatalf("relay forward failed: %d %v", code, fwdResp)
	}

	// Receiver decrypts forwarded opaque ciphertext and verifies exact SHA-256 of restored CJK business file!
	recvCipher, _ := base64.StdEncoding.DecodeString(fwdResp["opaqueCiphertext"].(string))
	decrypted, err := relay.OpenE2EEFrame(dstKey, sessID, 1, recvCipher)
	if err != nil {
		t.Fatalf("receiver E2EE decrypt failed: %v", err)
	}
	restoredPath := filepath.Join(tmp, "restored-win", "研发部", "多备一份文档", "最终验收报告.txt")
	_ = os.MkdirAll(filepath.Dir(restoredPath), 0o750)
	_ = os.WriteFile(restoredPath, decrypted, 0o640)
	gotSum := sha256.Sum256(decrypted)
	if hex.EncodeToString(gotSum[:]) != hex.EncodeToString(origSum[:]) {
		t.Fatalf("restored payload sha256 mismatch")
	}

	// Exceeding traffic quota (>256 B) MUST block immediately with 429 RELAY_QUOTA_EXCEEDED!
	oversized := bytes.Repeat([]byte("X"), 300)
	code, quotaResp := doJSON("POST", "/api/v1/relay/sessions/"+sessID+"/forward", map[string]any{
		"sessionToken":  sessToken,
		"seq":           2,
		"ciphertextB64": base64.StdEncoding.EncodeToString(oversized),
	})
	if code != 429 || quotaResp["code"] != "RELAY_QUOTA_EXCEEDED" {
		t.Fatalf("expected 429 RELAY_QUOTA_EXCEEDED, got %d %v", code, quotaResp)
	}

	// Increase quota & open a second session to verify mid-hop interruption + old device revocation!
	_, _ = doJSON("PATCH", "/api/v1/relay/routes/"+routeID, map[string]any{"quotaBytes": 8192})
	code, sess2Resp := doJSON("POST", "/api/v1/relay/sessions", map[string]any{"routeId": routeID})
	if code != 201 {
		t.Fatalf("open relay session 2: %d %v", code, sess2Resp)
	}
	sess2ID := sess2Resp["session"].(map[string]any)["id"].(string)
	code, intResp := doJSON("POST", "/api/v1/relay/sessions/"+sess2ID+"/close", map[string]any{"state": "interrupted"})
	if code != 200 || intResp["retryOnlyThisHop"] != true || intResp["storedAsReplica"] != false {
		t.Fatalf("interrupted relay hop must set retryOnlyThisHop=true, got %d %v", code, intResp)
	}

	// Open session 3, then REVOKE old device nodeAID -> active relay session 3 MUST be immediately terminated!
	code, sess3Resp := doJSON("POST", "/api/v1/relay/sessions", map[string]any{"routeId": routeID})
	if code != 201 {
		t.Fatalf("open relay session 3: %d %v", code, sess3Resp)
	}
	sess3 := sess3Resp["session"].(map[string]any)
	sess3ID := sess3["id"].(string)
	sess3Tok := sess3["sessionToken"].(string)

	code, revResp := doJSON("POST", "/api/v1/nodes/"+nodeAID+"/revoke", nil)
	if code != 200 || revResp["revoked"] != true || int(revResp["revokedRelaySessions"].(float64)) < 1 {
		t.Fatalf("expected node revoke to terminate active relay session, got %d %v", code, revResp)
	}
	// Forwarding on revoked session MUST fail!
	code, fwdAfterRev := doJSON("POST", "/api/v1/relay/sessions/"+sess3ID+"/forward", map[string]any{
		"sessionToken":  sess3Tok,
		"seq":           1,
		"ciphertextB64": base64.StdEncoding.EncodeToString(sealedFrame),
	})
	if code != 409 && code != 403 {
		t.Fatalf("expected revoked relay session forward denied, got %d %v", code, fwdAfterRev)
	}
	// Opening new relay session for revoked device MUST fail with 403 DEVICE_REVOKED!
	code, newAfterRev := doJSON("POST", "/api/v1/relay/sessions", map[string]any{"routeId": routeID})
	if code != 403 || newAfterRev["code"] != "DEVICE_REVOKED" {
		t.Fatalf("expected 403 DEVICE_REVOKED for revoked device relay open, got %d %v", code, newAfterRev)
	}
	// Desktop reconcile for revoked device MUST also fail with 409 DEVICE_REVOKED!
	code, recAfterRev := doJSON("POST", "/api/v1/desktop/nodes/"+nodeAID+"/reconcile", map[string]any{"journal": []any{}})
	if code != 409 || recAfterRev["code"] != "DEVICE_REVOKED" {
		t.Fatalf("expected 409 DEVICE_REVOKED on desktop reconcile, got %d %v", code, recAfterRev)
	}
}
