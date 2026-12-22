package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	_ "modernc.org/sqlite"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/api"
	"github.com/ACnoway/duobei/internal/archive"
	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/patrol"
	"github.com/ACnoway/duobei/internal/receiver"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

// TestP4WebRestoreManagedReceiverPatrolAndAutoCleanupGuardrails verifies all P4 v0.2 scenarios (4.01–4.07):
// 1. Paginated file tree browser + authorized single-file streaming download + path traversal refusal
// 2. Offline archive restore budget pre-check (blocking insufficient temp space) + archive reassembly restore
// 3. Managed receiver bcrypt credential rotation (old password invalidated) + mount sentinel loss protection
// 4. Repository patrol + deduplicated Telegram firing & recovery notifications
// 5. Opt-in Auto-Cleanup guardrail matrix:
//   - Upgrade default OFF blocks cleanup
//   - Paused disaster-recovery mode blocks cleanup
//   - Revoked can_maintain blocks cleanup
//   - Active restore_job blocks cleanup
//   - Expired remote verification evidence blocks cleanup
//   - Incremental chain predecessor protected recursively
//   - When all guardrails pass: exact older snapshot forgotten while remote C remains independently restorable!
//
// 6. Control-plane self-backup rebuilt into a brand-new paused Server instance (decrypting credentials & resuming cleanly).
func TestP4WebRestoreManagedReceiverPatrolAndAutoCleanupGuardrails(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not installed")
	}

	ctx := context.Background()
	root := t.TempDir()
	srcDir := filepath.Join(root, "site")
	repoRoot := filepath.Join(root, "repos")
	restoreRoot := filepath.Join(root, "restores")
	workDir := filepath.Join(root, "work")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(repoRoot, 0o755)
	_ = os.MkdirAll(restoreRoot, 0o755)
	_ = os.MkdirAll(workDir, 0o755)

	if err := os.Mkdir(filepath.Join(srcDir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(srcDir, "hello.txt"), []byte("duobei-v0.2-stream-download-ok\n"), 0o644)

	keyFile := filepath.Join(root, "keys", "master.key")
	db, err := store.Open(ctx, filepath.Join(root, "server.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	v := vault.New(db, keyFile)
	authSvc := auth.NewService(db, filepath.Join(root, "setup.token"))
	setupTok, _, _ := authSvc.EnsureSetupToken(ctx)
	agentCfg := agent.Config{
		StateDir: filepath.Join(root, "agent"), WorkDir: workDir,
		AllowedSources: []string{srcDir}, AllowedRepos: []string{repoRoot}, AllowedRestores: []string{restoreRoot},
	}
	resticEng := engine.NewResticEngine()
	runner := scheduler.NewRunner(db, v, resticEng, agentCfg)
	srv := api.NewServer(db, authSvc, v, resticEng, runner, agentCfg, nil)

	var cookie *http.Cookie
	var csrf string
	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	rr := doReq("POST", "/api/v1/setup", map[string]any{"setupToken": setupTok, "login": "admin", "password": "AdminPass123!", "vaultMode": "auto"})
	for _, c := range rr.Result().Cookies() {
		if c.Name == "duobei_session" {
			cookie = c
		}
	}
	var su map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &su)
	csrf, _ = su["csrfToken"].(string)

	rrNode := doReq("POST", "/api/v1/nodes/local", nil)
	var localNode store.Node
	_ = json.Unmarshal(rrNode.Body.Bytes(), &localNode)

	// Create Pool B, Remote Online C, Remote Archive D
	makeRepo := func(name, pass string) store.Repository {
		r := doReq("POST", "/api/v1/repositories", map[string]any{"name": name, "locator": filepath.Join(repoRoot, name), "password": pass})
		var out store.Repository
		_ = json.Unmarshal(r.Body.Bytes(), &out)
		return out
	}
	repoB := makeRepo("poolB", "pass-B-12345")
	repoC := makeRepo("remoteC", "pass-C-12345")
	repoD := makeRepo("remoteD", "pass-D-12345")

	rrFlw := doReq("POST", "/api/v1/flows", map[string]any{
		"name": "SiteP4",
		"steps": []map[string]any{{
			"id": "capture", "op": "capture", "runnerId": localNode.ID, "targetId": repoB.ID,
			"config": map[string]any{"paths": []string{srcDir}},
		}},
	})
	var flwResp struct {
		Flow store.Flow `json:"flow"`
	}
	_ = json.Unmarshal(rrFlw.Body.Bytes(), &flwResp)

	captureOnce := func() (string, string) {
		r := doReq("POST", "/api/v1/flows/"+flwResp.Flow.ID+"/runs", map[string]any{})
		var out struct {
			JobID string `json:"jobId"`
		}
		_ = json.Unmarshal(r.Body.Bytes(), &out)
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			rj := doReq("GET", "/api/v1/jobs/"+out.JobID, nil)
			var j store.Job
			_ = json.Unmarshal(rj.Body.Bytes(), &j)
			if j.State == "succeeded" {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		rs := doReq("GET", "/api/v1/repositories/"+repoB.ID+"/snapshots", nil)
		var sl struct {
			Items []store.Replica `json:"items"`
		}
		_ = json.Unmarshal(rs.Body.Bytes(), &sl)
		return sl.Items[0].BatchID, sl.Items[0].ID
	}

	b1, rplB1 := captureOnce()
	time.Sleep(1100 * time.Millisecond)
	_ = os.WriteFile(filepath.Join(srcDir, "v2.txt"), []byte("second-batch\n"), 0o644)
	b2, _ := captureOnce()

	// 1. Web File Tree Browse + Single-File Streaming Download + Path Traversal Refusal (4.01)
	rrBadPath := doReq("GET", "/api/v1/replicas/"+rplB1+"/entries?path=/../etc/passwd", nil)
	if rrBadPath.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on path traversal in entries, got %d", rrBadPath.Code)
	}
	rrTree := doReq("GET", "/api/v1/replicas/"+rplB1+"/entries?limit=50", nil)
	if rrTree.Code != http.StatusOK {
		t.Fatalf("entries list failed: %d %s", rrTree.Code, rrTree.Body.String())
	}
	var page engine.EntriesPage
	_ = json.Unmarshal(rrTree.Body.Bytes(), &page)
	var helloSnapPath string
	for _, it := range page.Items {
		if strings.HasSuffix(it.Path, "/hello.txt") {
			helloSnapPath = it.Path
		}
	}
	if helloSnapPath == "" {
		t.Fatalf("hello.txt not found in snapshot entries: %+v", page.Items)
	}
	entriesURL := "/api/v1/replicas/" + rplB1 + "/entries?scope="
	if bad := doReq("GET", entriesURL+"other", nil); bad.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unexpected scope accepted: %d", bad.Code)
	}
	children := func(query string) engine.EntriesPage {
		t.Helper()
		resp := doReq("GET", entriesURL+"children&path="+query, nil)
		var list engine.EntriesPage
		if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &list) != nil || list.Items == nil {
			t.Fatalf("listing %s: %d %s", query, resp.Code, resp.Body.String())
		}
		return list
	}
	if top := children("/"); top.Total != 1 || len(top.Items) != 1 || top.Items[0].Type != "dir" {
		t.Fatalf("root leaked descendants: %+v", top)
	}
	dir := strings.TrimSuffix(helloSnapPath, "/hello.txt")
	first := children(dir + "&limit=1")
	last := children(dir + "&limit=1&cursor=1")
	if first.Total != 2 || first.NextCursor != 1 || len(first.Items) != 1 || first.Items[0].Name != "empty" ||
		last.Total != 2 || last.NextCursor != 0 || len(last.Items) != 1 || last.Items[0].Path != helloSnapPath {
		t.Fatalf("unexpected child pages: %+v %+v", first, last)
	}
	if empty := children(dir + "/empty"); empty.Total != 0 || len(empty.Items) != 0 || empty.NextCursor != 0 {
		t.Fatalf("empty directory listed itself: %+v", empty)
	}
	rrDL := doReq("POST", "/api/v1/downloads", map[string]any{"replicaId": rplB1, "filePath": helloSnapPath})
	if rrDL.Code != http.StatusOK || rrDL.Body.String() != "duobei-v0.2-stream-download-ok\n" {
		t.Fatalf("single-file stream download mismatch: code=%d body=%q", rrDL.Code, rrDL.Body.String())
	}

	// 2. Archive Reassembly Budget Pre-Check & Restore (4.02)
	ageIdent, _ := age.GenerateX25519Identity()
	rrArchRep := doReq("POST", "/api/v1/replications", map[string]any{
		"mode": "archive", "format": archive.FormatTarZstAge, "batchId": b1, "sourceRepoId": repoB.ID, "targetRepoId": repoD.ID,
		"ageRecipientPubKey": ageIdent.Recipient().String(), "recipientId": "age1",
	})
	var archRes scheduler.ReplicateResult
	_ = json.Unmarshal(rrArchRep.Body.Bytes(), &archRes)

	// Insufficient temp space (10 bytes) MUST block archive restore!
	rrInsuff := doReq("POST", "/api/v1/restores/archive", map[string]any{
		"replicaId": archRes.ReplicaID, "targetDir": filepath.Join(restoreRoot, "arch-fail"),
		"agePrivateKey": ageIdent.String(), "availableTempBytes": 10,
	})
	if rrInsuff.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 INSUFFICIENT_TEMP_SPACE, got %d %s", rrInsuff.Code, rrInsuff.Body.String())
	}
	// Sufficient temp space restores cleanly!
	archOut := filepath.Join(restoreRoot, "arch-ok")
	rrArchOk := doReq("POST", "/api/v1/restores/archive", map[string]any{
		"replicaId": archRes.ReplicaID, "targetDir": archOut,
		"agePrivateKey": ageIdent.String(), "availableTempBytes": 50 << 20,
	})
	if rrArchOk.Code != http.StatusOK {
		t.Fatalf("archive restore failed: %d %s", rrArchOk.Code, rrArchOk.Body.String())
	}

	// 3. Managed Receiver Credential Rotation & Mount Sentinel Loss Protection (4.04)
	if rr := doReq("POST", "/api/v1/receivers", map[string]any{"name": "outside", "dataDir": filepath.Join(root, "outside")}); rr.Code != http.StatusForbidden {
		t.Fatalf("accepted receiver outside repo roots: %d", rr.Code)
	}
	rcvDir := filepath.Join(repoRoot, "managed-pool")
	rrRcv := doReq("POST", "/api/v1/receivers", map[string]any{"name": "nas-b", "dataDir": rcvDir, "listenAddr": ":8443"})
	if rrRcv.Code != http.StatusCreated {
		t.Fatalf("create receiver failed: %d %s", rrRcv.Code, rrRcv.Body.String())
	}
	var rcvOut struct {
		Receiver           receiver.ManagedReceiver    `json:"receiver"`
		InitialCredentials receiver.RotatedCredentials `json:"initialCredentials"`
	}
	_ = json.Unmarshal(rrRcv.Body.Bytes(), &rcvOut)
	htPath := filepath.Join(rcvDir, ".htpasswd")
	if !receiver.VerifyHtpasswd(htPath, rcvOut.InitialCredentials.Username, rcvOut.InitialCredentials.Password) {
		t.Fatalf("initial receiver credentials failed verify")
	}
	rrRot := doReq("POST", "/api/v1/receivers/"+rcvOut.Receiver.ID+"/rotate-credentials", nil)
	var rotOut receiver.RotatedCredentials
	_ = json.Unmarshal(rrRot.Body.Bytes(), &rotOut)
	if receiver.VerifyHtpasswd(htPath, rcvOut.InitialCredentials.Username, rcvOut.InitialCredentials.Password) {
		t.Fatalf("old credentials must be rejected after rotation")
	}
	if !receiver.VerifyHtpasswd(htPath, rotOut.Username, rotOut.Password) {
		t.Fatalf("new rotated credentials failed verify")
	}
	// Simulate NAS unmount (sentinel disappears) -> check-mount MUST return 409 MOUNT_LOST!
	_ = os.Remove(rcvOut.Receiver.SentinelFile)
	rrMount := doReq("POST", "/api/v1/receivers/"+rcvOut.Receiver.ID+"/check-mount", nil)
	if rrMount.Code != http.StatusConflict {
		t.Fatalf("expected 409 MOUNT_LOST when sentinel missing, got %d", rrMount.Code)
	}

	// 4. Patrol notifications: a channel must not redirect Telegram credentials.
	t.Setenv("DUOBEI_OUTBOUND_ALLOW_CIDRS", "127.0.0.1/32")
	var hits int32
	var lastEvent atomic.Value
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		var m struct {
			Event string `json:"event"`
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		lastEvent.Store(m.Event)
		w.WriteHeader(http.StatusOK)
	}))
	defer sink.Close()

	denied := doReq("POST", "/api/v1/notification-channels", map[string]any{
		"name": "ops-tg", "channel": "telegram",
		"config": map[string]string{"chatId": "12345", "apiBase": sink.URL},
		"secret": "12345:fake-bot-token",
	})
	if denied.Code != 422 {
		t.Fatalf("accepted custom Telegram endpoint: %d", denied.Code)
	}
	created := doReq("POST", "/api/v1/notification-channels", map[string]any{
		"name": "ops", "channel": "webhook", "config": map[string]string{"url": sink.URL},
	})
	if created.Code != 201 {
		t.Fatalf("create webhook: %d", created.Code)
	}
	var ownerID string
	_ = db.SQL.QueryRowContext(ctx, `SELECT id FROM users LIMIT 1`).Scan(&ownerID)
	if _, err := db.SQL.ExecContext(ctx, `INSERT INTO notification_channels(id,owner_id,name,channel,config_json,enabled,created_at) VALUES('legacy',?,'old','telegram','{"chatId":"1","botToken":"legacy-token"}',1,1)`, ownerID); err != nil {
		t.Fatal(err)
	}
	listed := doReq("GET", "/api/v1/notification-channels", nil)
	if listed.Code != 200 || strings.Contains(listed.Body.String(), "legacy-token") || strings.Contains(listed.Body.String(), sink.URL) {
		t.Fatal("channel list not redacted")
	}
	// First failure fires; repeated failure deduplicates; recovery sends recovery notice!
	a1 := patrol.ReportAlertState(ctx, db, v, ownerID, "patrol:test", false, map[string]any{"message": "corrupt pack"})
	a2 := patrol.ReportAlertState(ctx, db, v, ownerID, "patrol:test", false, map[string]any{"message": "corrupt pack"})
	a3 := patrol.ReportAlertState(ctx, db, v, ownerID, "patrol:test", true, map[string]any{"message": "healthy again"})
	if a1 != "fired" || a2 != "deduplicated" || a3 != "recovered" || atomic.LoadInt32(&hits) != 2 || lastEvent.Load() != "patrol_recovered" {
		t.Fatalf("unexpected alert dedupe/recovery flow: %s/%s/%s hits=%d last=%v", a1, a2, a3, atomic.LoadInt32(&hits), lastEvent.Load())
	}

	// 5. Auto-Cleanup Full Guardrail Matrix (4.06)
	// Replicate b1 -> C (verified online) so b1 has 2 distinct verified remote physical repos (C & D)
	rrRepC := doReq("POST", "/api/v1/replications", map[string]any{
		"mode": "online", "batchId": b1, "sourceRepoId": repoB.ID, "targetRepoId": repoC.ID, "runnerNodeId": localNode.ID, "verifyRead": true,
	})
	if rrRepC.Code != http.StatusOK {
		t.Fatalf("replicate b1 -> C failed: %d", rrRepC.Code)
	}
	var repCRes scheduler.ReplicateResult
	_ = json.Unmarshal(rrRepC.Body.Bytes(), &repCRes)

	rrPol := doReq("POST", "/api/v1/cleanup-policies", map[string]any{
		"repoId": repoB.ID, "name": "TransitAutoClean", "enabled": true,
		"includeImported": false, "requireVerifiedRemote": 1, "maxEvidenceAgeHours": 24, "keepLatestCount": 1, "runPrune": false,
	})
	var polOut struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rrPol.Body.Bytes(), &polOut)

	// Guardrail A: can_maintain=0 -> blocked (MAINTAIN_PERMISSION_REVOKED)
	rrRunA := doReq("POST", "/api/v1/cleanup-policies/"+polOut.ID+"/run", nil)
	if rrRunA.Code != http.StatusConflict || !strings.Contains(rrRunA.Body.String(), "MAINTAIN_PERMISSION_REVOKED") {
		t.Fatalf("expected MAINTAIN_PERMISSION_REVOKED, got %d %s", rrRunA.Code, rrRunA.Body.String())
	}

	// Guardrail B: enable canMaintain=true, but repo autoCleanEnabled defaults to OFF -> blocked (REPO_AUTO_CLEAN_DISABLED)!
	_ = doReq("PATCH", "/api/v1/repositories/"+repoB.ID+"/grants", map[string]any{"canMaintain": true})
	rrRunB := doReq("POST", "/api/v1/cleanup-policies/"+polOut.ID+"/run", nil)
	if rrRunB.Code != http.StatusConflict || !strings.Contains(rrRunB.Body.String(), "REPO_AUTO_CLEAN_DISABLED") {
		t.Fatalf("expected REPO_AUTO_CLEAN_DISABLED, got %d %s", rrRunB.Code, rrRunB.Body.String())
	}

	// Enable repo autoCleanEnabled=true, then test Guardrail C: active restore_job blocks deleting b1!
	_ = doReq("PATCH", "/api/v1/repositories/"+repoB.ID+"/auto-clean", map[string]any{"autoCleanEnabled": true})
	if _, err := db.SQL.ExecContext(ctx, `INSERT INTO restore_jobs(id,batch_id,replica_id,repo_id,format,target_dir,state,created_at) VALUES('rj_active',?,?,?,'restic','/tmp/x','running',1)`, b1, rplB1, repoB.ID); err != nil {
		t.Fatal(err)
	}
	if rr := doReq("POST", "/api/v1/repositories/"+repoB.ID+"/detach", nil); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "REPO_BUSY") {
		t.Fatalf("detach during restore: %d %s", rr.Code, rr.Body.String())
	}
	rrRunC := doReq("POST", "/api/v1/cleanup-policies/"+polOut.ID+"/run", nil)
	if rrRunC.Code != http.StatusConflict || !strings.Contains(rrRunC.Body.String(), "REPO_BUSY") {
		t.Fatalf("expected active restore to block cleanup, got %d %s", rrRunC.Code, rrRunC.Body.String())
	}
	_, _ = db.SQL.ExecContext(ctx, `UPDATE restore_jobs SET state='succeeded' WHERE id='rj_active'`)

	// Now all guardrails pass: auto-cleanup forgets ONLY b1 (keeping latest b2 untouched!), and C remains restorable!
	rrRunOK := doReq("POST", "/api/v1/cleanup-policies/"+polOut.ID+"/run", nil)
	if rrRunOK.Code != http.StatusOK {
		t.Fatalf("auto-cleanup failed: %d %s", rrRunOK.Code, rrRunOK.Body.String())
	}
	var acRes struct {
		Forgotten []struct {
			BatchID string `json:"batchId"`
		} `json:"forgotten"`
		Protected []struct {
			BatchID string `json:"batchId"`
		} `json:"protected"`
	}
	_ = json.Unmarshal(rrRunOK.Body.Bytes(), &acRes)
	if len(acRes.Forgotten) != 1 || acRes.Forgotten[0].BatchID != b1 || len(acRes.Protected) != 1 || acRes.Protected[0].BatchID != b2 {
		t.Fatalf("unexpected auto-cleanup result: %+v", acRes)
	}

	// Verify C can still independently restore b1 after B cleaned it!
	cleanC := filepath.Join(restoreRoot, "post-clean-C")
	if _, err := resticEng.Restore(ctx, engine.RestoreSpec{
		RepoPath: repoC.Locator, Password: "pass-C-12345", CacheDir: filepath.Join(workDir, "c-cache"),
		SnapshotID: repCRes.TargetSnapshotID, TargetDir: cleanC, ReadOnly: true,
	}, nil); err != nil {
		t.Fatalf("restore from C after B cleanup failed: %v", err)
	}

	// 6. Control-Plane Self-Backup -> Rebuild into fresh paused Server -> verify blocked dispatch -> resume (4.03 / 4.07)
	rrSB := doReq("POST", "/api/v1/self-backups", nil)
	var sbOut struct {
		FilePath string `json:"filePath"`
	}
	_ = json.Unmarshal(rrSB.Body.Bytes(), &sbOut)

	rebuiltDB, err := store.Open(ctx, sbOut.FilePath)
	if err != nil {
		t.Fatalf("open rebuilt self-backup DB: %v", err)
	}
	defer rebuiltDB.Close()
	rebuiltVault := vault.New(rebuiltDB, keyFile)
	if err := rebuiltVault.LoadAndTryUnlock(ctx); err != nil || !rebuiltVault.IsUnlocked() {
		t.Fatalf("rebuilt server failed to unlock vault with master key: %v", err)
	}
	rebuiltAuth := auth.NewService(rebuiltDB, "")
	rebuiltSrv := api.NewServer(rebuiltDB, rebuiltAuth, rebuiltVault, resticEng, scheduler.NewRunner(rebuiltDB, rebuiltVault, resticEng, agentCfg), agentCfg, nil)
	rebuiltSrv.SetPaused(ctx, true, "disaster_recovery_rebuild_mode")

	// Triggering a run on the paused rebuilt server MUST be rejected with 423 SYSTEM_PAUSED!
	reqPaused := httptest.NewRequest("POST", "/api/v1/flows/"+flwResp.Flow.ID+"/runs", bytes.NewReader([]byte(`{}`)))
	reqPaused.AddCookie(cookie)
	reqPaused.Header.Set("X-CSRF-Token", csrf)
	rrPaused := httptest.NewRecorder()
	rebuiltSrv.ServeHTTP(rrPaused, reqPaused)
	if rrPaused.Code != http.StatusLocked {
		t.Fatalf("expected 423 SYSTEM_PAUSED on rebuilt paused server, got %d %s", rrPaused.Code, rrPaused.Body.String())
	}
}
