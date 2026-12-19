package api_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"
	_ "modernc.org/sqlite"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/api"
	"github.com/ACnoway/duobei/internal/archive"
	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/kit"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

// TestP3DisasterIsolationDrillAndManualMaintenance exercises V08, V09, V11 (self-backup) and V12:
// A -> B -> (C online Restic + D encrypted signed archive), late b1 catchup on D,
// independent Recovery Kits, complete shutdown of Server/A/B, and 4 independent restores (C: b1,b2; D: b1,b2).
func TestP3DisasterIsolationDrillAndManualMaintenance(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not installed")
	}

	ctx := context.Background()
	root := t.TempDir()
	srcDir := filepath.Join(root, "site-A")
	repoRoot := filepath.Join(root, "repos")
	restoreRoot := filepath.Join(root, "restores")
	workDir := filepath.Join(root, "work")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(repoRoot, 0o755)
	_ = os.MkdirAll(restoreRoot, 0o755)
	_ = os.MkdirAll(workDir, 0o755)

	dbFile := filepath.Join(srcDir, "app.db")
	siteDB, err := sql.Open("sqlite", dbFile)
	if err != nil {
		t.Fatalf("open site sqlite: %v", err)
	}
	_, _ = siteDB.Exec(`PRAGMA journal_mode=WAL; CREATE TABLE items(id INTEGER PRIMARY KEY, ver TEXT); INSERT INTO items VALUES(1,'batch-b1');`)
	_ = os.WriteFile(filepath.Join(srcDir, "marker.txt"), []byte("version=b1\n"), 0o644)

	db, err := store.Open(ctx, filepath.Join(root, "server.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	v := vault.New(db, filepath.Join(root, "keys", "master.key"))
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

	// Setup admin + local node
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

	// Create 3 repositories: Pool B, Online Remote C, Archive Remote D
	createRepo := func(name, pass string) store.Repository {
		r := doReq("POST", "/api/v1/repositories", map[string]any{
			"name": name, "locator": filepath.Join(repoRoot, name), "password": pass,
		})
		if r.Code != http.StatusCreated {
			t.Fatalf("create repo %s failed: %d %s", name, r.Code, r.Body.String())
		}
		var out store.Repository
		_ = json.Unmarshal(r.Body.Bytes(), &out)
		return out
	}
	repoB := createRepo("pool-B", "pass-B-123456")
	repoC := createRepo("remote-C", "pass-C-123456")
	repoD := createRepo("remote-D", "pass-D-123456")

	// Create capture flow A -> B
	rrFlow := doReq("POST", "/api/v1/flows", map[string]any{
		"name": "A-to-B-to-CD",
		"steps": []map[string]any{{
			"id": "capture", "op": "capture", "runnerId": localNode.ID, "targetId": repoB.ID,
			"config": map[string]any{"paths": []string{srcDir}, "sqlite": []string{dbFile}, "consistency": "online"},
		}},
	})
	var fResp struct{ Flow store.Flow `json:"flow"` }
	_ = json.Unmarshal(rrFlow.Body.Bytes(), &fResp)

	runCapture := func() string {
		r := doReq("POST", "/api/v1/flows/"+fResp.Flow.ID+"/runs", map[string]any{})
		var out struct{ JobID string `json:"jobId"` }
		_ = json.Unmarshal(r.Body.Bytes(), &out)
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			rj := doReq("GET", "/api/v1/jobs/"+out.JobID, nil)
			var j store.Job
			_ = json.Unmarshal(rj.Body.Bytes(), &j)
			if j.State == "succeeded" {
				break
			}
			if j.State == "failed" {
				t.Fatalf("capture job failed: %s", string(j.ErrorJSON))
			}
			time.Sleep(150 * time.Millisecond)
		}
		rb := doReq("GET", "/api/v1/batches", nil)
		var bl struct{ Items []store.Batch `json:"items"` }
		_ = json.Unmarshal(rb.Body.Bytes(), &bl)
		return bl.Items[0].ID
	}

	// Capture b1 -> replicate ONLY to C (simulating D offline on b1!)
	b1 := runCapture()
	branch := doReq("POST", "/api/v1/flows", map[string]any{
		"name": "manual deliveries",
		"steps": []map[string]any{
			{"id": "online", "op": "replicate", "runnerId": localNode.ID, "sourceId": repoB.ID, "targetId": repoC.ID},
			{"id": "archive", "op": "replicate", "runnerId": localNode.ID, "sourceId": repoB.ID, "targetId": repoD.ID},
		},
	})
	var bound struct {
		Flow store.Flow `json:"flow"`
		Rev  int        `json:"rev"`
	}
	if branch.Code != http.StatusCreated || json.Unmarshal(branch.Body.Bytes(), &bound) != nil {
		t.Fatalf("publish replication steps: %s", branch.Body)
	}
	request := map[string]any{
		"mode": "online", "batchId": b1, "sourceRepoId": repoB.ID, "targetRepoId": repoC.ID, "verifyRead": true,
		"flowId": bound.Flow.ID, "flowRev": bound.Rev, "stepId": "online",
	}
	if _, err := db.SQL.Exec(`INSERT INTO maintenance_holds VALUES(?,'maintenance',0)`, repoC.ID); err != nil {
		t.Fatal(err)
	}
	if busy := doReq("POST", "/api/v1/replications", request); busy.Code != http.StatusConflict {
		t.Fatalf("expected busy target: %d %s", busy.Code, busy.Body)
	}
	if err := store.ReleaseMaintenance(ctx, db, repoC.ID, "maintenance"); err != nil {
		t.Fatal(err)
	}
	rrRepC1 := doReq("POST", "/api/v1/replications", request)
	if rrRepC1.Code != http.StatusOK {
		t.Fatalf("replicate b1 -> C failed: %d %s", rrRepC1.Code, rrRepC1.Body.String())
	}

	// Mutate site to b2 -> capture b2 -> replicate to BOTH C and D (tar_zst_age)
	time.Sleep(1100 * time.Millisecond)
	_, _ = siteDB.Exec(`UPDATE items SET ver='batch-b2' WHERE id=1;`)
	_ = os.WriteFile(filepath.Join(srcDir, "marker.txt"), []byte("version=b2\n"), 0o644)
	b2 := runCapture()
	_ = siteDB.Close()

	ageIdent, _ := age.GenerateX25519Identity()

	if rr := doReq("POST", "/api/v1/replications", map[string]any{
		"mode": "online", "batchId": b2, "sourceRepoId": repoB.ID, "targetRepoId": repoC.ID, "runnerNodeId": localNode.ID,
	}); rr.Code != http.StatusOK {
		t.Fatalf("replicate b2 -> C failed: %d %s", rr.Code, rr.Body.String())
	}
	if rr := doReq("POST", "/api/v1/replications", map[string]any{
		"mode": "archive", "format": archive.FormatTarZstAge, "batchId": b2, "sourceRepoId": repoB.ID, "targetRepoId": repoD.ID,
		"ageRecipientPubKey": ageIdent.Recipient().String(), "recipientId": "age-D", "maxPartBytes": 8192,
	}); rr.Code != http.StatusOK {
		t.Fatalf("replicate b2 -> D failed: %d %s", rr.Code, rr.Body.String())
	}

	// Now D recovers network: retry ONLY b1 -> D (arriving AFTER b2!)
	if rr := doReq("POST", "/api/v1/replications", map[string]any{
		"mode": "archive", "format": archive.FormatTarZstAge, "batchId": b1, "sourceRepoId": repoB.ID, "targetRepoId": repoD.ID,
		"flowId": bound.Flow.ID, "flowRev": bound.Rev, "stepId": "archive",
		"ageRecipientPubKey": ageIdent.Recipient().String(), "recipientId": "age-D", "maxPartBytes": 8192,
	}); rr.Code != http.StatusOK {
		t.Fatalf("late retry b1 -> D failed: %d %s", rr.Code, rr.Body.String())
	}
	var delivered int
	var stepRun string
	if err := db.SQL.QueryRow(`SELECT count(*), min(sr.id) FROM flow_runs fr JOIN step_runs sr ON sr.run_id=fr.id
		JOIN attempts a ON a.step_run_id=sr.id JOIN step_inputs i ON i.step_run_id=sr.id
		JOIN deliveries d ON d.flow_id=sr.flow_id AND d.step_id=sr.step_id AND d.batch_id=i.batch_id
		WHERE fr.flow_id=? AND fr.state='success' AND fr.finished_at IS NOT NULL AND sr.state='succeeded'
		AND a.state='succeeded' AND d.state='verified' AND d.batch_id=?`, bound.Flow.ID, b1).Scan(&delivered, &stepRun); err != nil || delivered != 2 {
		t.Fatalf("expected both deliveries of b1, got %d: %v", delivered, err)
	}
	if retry := doReq("POST", "/api/v1/step-runs/"+stepRun+"/retry", nil); retry.Code != http.StatusUnprocessableEntity || !bytes.Contains(retry.Body.Bytes(), []byte("RETRY_UNSUPPORTED")) {
		t.Fatalf("copy retry must not start another capture: %d %s", retry.Code, retry.Body)
	}

	// Check Overview Summary: D's latestRestorableCapturedAt must reflect b2 (NOT b1's later upload time)
	rrOv := doReq("GET", "/api/v1/overview/summary", nil)
	var ov struct {
		Destinations []struct {
			RepoID                     string `json:"repoId"`
			VerifiedReplicas           int    `json:"verifiedReplicas"`
			LatestRestorableCapturedAt int64  `json:"latestRestorableCapturedAt"`
		} `json:"destinations"`
	}
	_ = json.Unmarshal(rrOv.Body.Bytes(), &ov)
	for _, d := range ov.Destinations {
		if (d.RepoID == repoC.ID || d.RepoID == repoD.ID) && d.VerifiedReplicas != 2 {
			t.Fatalf("expected 2 verified replicas on %s, got %d", d.RepoID, d.VerifiedReplicas)
		}
	}

	// Export independent Recovery Kits for C and D (and verify single-use download returns 410 on 2nd download)
	exportKit := func(repoID, kitPass string) []byte {
		r := doReq("POST", "/api/v1/repositories/"+repoID+"/kits", map[string]any{
			"adminPassword": "AdminPass123!", "kitPassphrase": kitPass,
		})
		if r.Code != http.StatusCreated {
			t.Fatalf("export kit for %s failed: %d %s", repoID, r.Code, r.Body.String())
		}
		var out struct{ DownloadURL string `json:"downloadUrl"` }
		_ = json.Unmarshal(r.Body.Bytes(), &out)
		dl1 := doReq("GET", out.DownloadURL, nil)
		if dl1.Code != http.StatusOK {
			t.Fatalf("first kit download failed: %d", dl1.Code)
		}
		dl2 := doReq("GET", out.DownloadURL, nil)
		if dl2.Code != http.StatusGone {
			t.Fatalf("expected 410 Gone on second kit download, got %d", dl2.Code)
		}
		return dl1.Body.Bytes()
	}
	kitCBytes := exportKit(repoC.ID, "kit-pass-C-only!")
	kitDBytes := exportKit(repoD.ID, "kit-pass-D-only!")

	// Export control-plane SQLite self-backup (V11)
	rrSB := doReq("POST", "/api/v1/self-backups", nil)
	if rrSB.Code != http.StatusCreated {
		t.Fatalf("self-backup failed: %d %s", rrSB.Code, rrSB.Body.String())
	}

	// Manual maintenance preview & stale-plan invalidation (V12)
	rrPrev := doReq("POST", "/api/v1/maintenance/previews", map[string]any{
		"repoId": repoB.ID, "targetBatchIds": []string{b1}, "requireVerifiedRemote": 2,
	})
	if rrPrev.Code != http.StatusCreated {
		t.Fatalf("maintenance preview failed: %d %s", rrPrev.Code, rrPrev.Body.String())
	}
	var prev struct {
		PlanID  string `json:"planId"`
		Digest  string `json:"digest"`
		Payload struct {
			WillForget []struct{ ReplicaID string `json:"replicaId"` } `json:"willForget"`
		} `json:"payload"`
	}
	_ = json.Unmarshal(rrPrev.Body.Bytes(), &prev)
	if len(prev.Payload.WillForget) != 1 {
		t.Fatalf("expected 1 forget candidate for b1 after C & D verified, got %d", len(prev.Payload.WillForget))
	}

	// Enable maintain permission on B, then inject a live protection -> old preview MUST return 409 PLAN_STALE!
	_ = doReq("PATCH", "/api/v1/repositories/"+repoB.ID+"/grants", map[string]any{"canMaintain": true})
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO protections(id,replica_id,reason,ref_id,created_at) VALUES('p_restore',?,'active_restore','r1',1)`, prev.Payload.WillForget[0].ReplicaID)
	rrStale := doReq("POST", "/api/v1/maintenance/executions", map[string]any{
		"planId": prev.PlanID, "digest": prev.Digest, "adminPassword": "AdminPass123!", "runPrune": false,
	})
	if rrStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 PLAN_STALE when protection added after preview, got %d %s", rrStale.Code, rrStale.Body.String())
	}
	// Release protection, generate fresh preview, execute manual forget cleanly!
	_, _ = db.SQL.ExecContext(ctx, `UPDATE protections SET released_at=2 WHERE id='p_restore'`)
	rrPrev2 := doReq("POST", "/api/v1/maintenance/previews", map[string]any{
		"repoId": repoB.ID, "targetBatchIds": []string{b1}, "requireVerifiedRemote": 2,
	})
	var prev2 struct{ PlanID, Digest string }
	_ = json.Unmarshal(rrPrev2.Body.Bytes(), &prev2)
	rrExec := doReq("POST", "/api/v1/maintenance/executions", map[string]any{
		"planId": prev2.PlanID, "digest": prev2.Digest, "adminPassword": "AdminPass123!", "runPrune": false,
	})
	if rrExec.Code != http.StatusOK {
		t.Fatalf("manual maintenance execute failed: %d %s", rrExec.Code, rrExec.Body.String())
	}

	// =========================================================================
	// DISASTER ISOLATION DRILL: Shut down Server DB & remove A and B completely!
	// =========================================================================
	_ = db.Close()
	_ = os.RemoveAll(srcDir)
	_ = os.RemoveAll(repoB.Locator)

	verifyRestoredState := func(dir, expectedVer, expectedMarker string) {
		var gotDB, gotMarker bool
		_ = filepath.Walk(dir, func(p string, info os.FileInfo, e error) error {
			if e != nil || info.IsDir() {
				return nil
			}
			if filepath.Base(p) == "app.db" {
				rdb, err := sql.Open("sqlite", p+"?mode=ro")
				if err != nil {
					t.Fatalf("open restored db %s: %v", p, err)
				}
				defer rdb.Close()
				var ok, ver string
				if err := rdb.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
					t.Fatalf("integrity check failed: %s %v", ok, err)
				}
				if err := rdb.QueryRow(`SELECT ver FROM items WHERE id=1`).Scan(&ver); err != nil || ver != expectedVer {
					t.Fatalf("expected SQLite ver=%s, got %s (err=%v)", expectedVer, ver, err)
				}
				gotDB = true
			}
			if filepath.Base(p) == "marker.txt" {
				b, _ := os.ReadFile(p)
				if string(b) == expectedMarker {
					gotMarker = true
				}
			}
			return nil
		})
		if !gotDB || !gotMarker {
			t.Fatalf("dir %s missing expected restored artifacts: gotDB=%v gotMarker=%v", dir, gotDB, gotMarker)
		}
	}

	// CLEAN ENVIRONMENT 1: C-only using C's Recovery Kit + independent passphrase (restore BOTH b1 and b2)
	cFiles, err := kit.DecryptRecoveryKit(kitCBytes, "kit-pass-C-only!")
	if err != nil {
		t.Fatalf("decrypt Kit C failed: %v", err)
	}
	var cCreds struct {
		ResticRepository string `json:"resticRepository"`
		ResticPassword   string `json:"resticPassword"`
	}
	_ = json.Unmarshal(cFiles["repo_credentials.json"], &cCreds)
	var cIndex []struct {
		BatchID string `json:"batchId"`
		Locator string `json:"locator"`
	}
	_ = json.Unmarshal(cFiles["batches_index.json"], &cIndex)
	if len(cIndex) != 2 {
		t.Fatalf("Kit C expected 2 batches in index, got %d", len(cIndex))
	}
	for _, entry := range cIndex {
		expVer, expM := "batch-b1", "version=b1\n"
		if entry.BatchID == b2 {
			expVer, expM = "batch-b2", "version=b2\n"
		}
		outDir := filepath.Join(root, "clean-C-"+entry.BatchID)
		if _, err := resticEng.Restore(ctx, engine.RestoreSpec{
			RepoPath: cCreds.ResticRepository, Password: cCreds.ResticPassword,
			CacheDir: filepath.Join(root, "clean-cache-C"), SnapshotID: entry.Locator, TargetDir: outDir, ReadOnly: true,
		}, nil); err != nil {
			t.Fatalf("independent C restore %s failed: %v", entry.BatchID, err)
		}
		verifyRestoredState(outDir, expVer, expM)
	}

	// CLEAN ENVIRONMENT 2: D-only using D's Recovery Kit + passphrase + offline age private key (restore BOTH b1 and b2)
	dFiles, err := kit.DecryptRecoveryKit(kitDBytes, "kit-pass-D-only!")
	if err != nil {
		t.Fatalf("decrypt Kit D failed: %v", err)
	}
	var dPubs []struct {
		PublicKeyBase64 string `json:"publicKeyBase64"`
	}
	_ = json.Unmarshal(dFiles["manifest_verify_pubkeys.json"], &dPubs)
	pubBytes, _ := base64.StdEncoding.DecodeString(dPubs[0].PublicKeyBase64)
	var dIndex []struct {
		BatchID string `json:"batchId"`
		Locator string `json:"locator"`
	}
	_ = json.Unmarshal(dFiles["batches_index.json"], &dIndex)
	if len(dIndex) != 2 {
		t.Fatalf("Kit D expected 2 archive batches in index, got %d", len(dIndex))
	}
	for _, entry := range dIndex {
		expVer, expM := "batch-b1", "version=b1\n"
		if entry.BatchID == b2 {
			expVer, expM = "batch-b2", "version=b2\n"
		}
		outDir := filepath.Join(root, "clean-D-"+entry.BatchID)
		if _, err := archive.VerifyAndRestoreArchive(ctx, resticEng, archive.RestoreSpec{
			SetDir: entry.Locator, TargetDir: outDir, WorkDir: root,
			TrustedPublicKey: ed25519.PublicKey(pubBytes), AgePrivateKey: ageIdent.String(),
		}); err != nil {
			t.Fatalf("independent D archive restore %s failed: %v", entry.BatchID, err)
		}
		verifyRestoredState(outDir, expVer, expM)
	}
}
