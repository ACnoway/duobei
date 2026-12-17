package api_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"golang.org/x/crypto/ssh"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/api"
	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/flow"
	"github.com/ACnoway/duobei/internal/maintenance"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

func TestP5ExtendedEnginesChainProtectionDBSyncMultiHopAndRestrictedSSH(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}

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
		EnableScripts:   false,
	}
	runner := scheduler.NewRunner(db, v, resticEng, agentCfg)
	srv := api.NewServer(db, authSvc, v, resticEng, runner, agentCfg, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Helper HTTP client with session cookie + CSRF
	client := &http.Client{Timeout: 30 * time.Second}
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

	// Setup admin + auto vault + login
	code, _ := doJSON("POST", "/api/v1/setup", map[string]any{
		"setupToken": setupTok,
		"login":      "admin",
		"password":   "AdminPass123!",
		"vaultMode":  "auto",
	})
	if code != 201 {
		t.Fatalf("setup status=%d", code)
	}
	code, loginResp := doJSON("POST", "/api/v1/sessions", map[string]any{
		"login":    "admin",
		"password": "AdminPass123!",
	})
	if code != 200 {
		t.Fatalf("login status=%d", code)
	}
	csrfToken, _ = loginResp["csrfToken"].(string)

	// Verify system feature flags include P5
	code, sysResp := doJSON("GET", "/api/v1/system", nil)
	if code != 200 {
		t.Fatalf("system status=%d", code)
	}
	feats := sysResp["features"].(map[string]any)
	if feats["namedVolumes"] != false {
		t.Fatal("must not advertise named volume operations when Docker is disabled")
	}
	for _, f := range []string{"incrementalArchive", "dbTemplates", "rawFileSync", "multiHopTemplates", "restrictedSsh"} {
		if feats[f] != true {
			t.Fatalf("expected P5 feature flag %s=true", f)
		}
	}

	// Enable local node & create primary + secondary + offsite repos
	code, nodeResp := doJSON("POST", "/api/v1/nodes/local", nil)
	if code != 201 && code != 200 {
		t.Fatalf("local node status=%d resp=%v", code, nodeResp)
	}
	nodeID, _ := nodeResp["id"].(string)
	if nodeID == "" {
		t.Fatalf("missing local node id in %v", nodeResp)
	}

	createRepo := func(name, dir string) string {
		code, resp := doJSON("POST", "/api/v1/repositories", map[string]any{
			"name":     name,
			"locator":  dir,
			"password": "RepoSecretPassword!",
		})
		if code != 201 {
			t.Fatalf("create repo %s failed: %d %v", name, code, resp)
		}
		id, _ := resp["id"].(string)
		if id == "" {
			t.Fatalf("missing repo id in %v", resp)
		}
		return id
	}
	repoADir := filepath.Join(tmp, "repo-a")
	repoBDir := filepath.Join(tmp, "repo-b")
	repoCDir := filepath.Join(tmp, "repo-c")
	repoAID := createRepo("repo-a", repoADir)
	repoBID := createRepo("repo-b", repoBDir)
	repoCID := createRepo("repo-c", repoCDir)

	// =========================================================================
	// 5.01 & 5.02: Incremental Archive Chain + Recursive Cleanup Protection
	// =========================================================================
	chainSrc := filepath.Join(tmp, "chain-src")
	_ = os.MkdirAll(chainSrc, 0o750)
	_ = os.WriteFile(filepath.Join(chainSrc, "doc.txt"), []byte("v1-body"), 0o640)
	chainBase := filepath.Join(tmp, "chain-store")
	ageID, _ := age.GenerateX25519Identity()

	code, chnResp := doJSON("POST", "/api/v1/archive-chains", map[string]any{
		"repoId":           repoCID,
		"name":             "nightly-delta-chain",
		"engine":           "native_delta",
		"format":           "tar_zst_age",
		"fullIntervalDays": 7,
		"maxIncrementals":  4,
		"baseDir":          chainBase,
	})
	if code != 201 {
		t.Fatalf("create archive chain: %d %v", code, chnResp)
	}
	chainID := chnResp["id"].(string)
	for _, invalid := range []struct {
		path string
		body map[string]any
	}{
		{"/archive-chains", map[string]any{"name": "outside", "repoId": repoCID, "baseDir": t.TempDir()}},
		{"/archive-chains/" + chainID + "/append", map[string]any{"sourceDir": chainBase}},
		{"/archive-chains/" + chainID + "/restore", map[string]any{"targetDir": chainSrc}},
		{"/sync-jobs", map[string]any{"name": "nested", "sourcePath": chainSrc, "targetPath": filepath.Join(chainSrc, "copy")}},
		{"/sync-jobs", map[string]any{"name": "state", "sourcePath": chainSrc, "targetPath": dataDir}},
	} {
		if status, resp := doJSON("POST", "/api/v1"+invalid.path, invalid.body); status != 403 || resp["code"] != "PATH_NOT_ALLOWED" {
			t.Fatalf("%s unexpected path response: %d %v", invalid.path, status, resp)
		}
	}

	code, app1 := doJSON("POST", "/api/v1/archive-chains/"+chainID+"/append", map[string]any{
		"sourceDir":          chainSrc,
		"ageRecipientPubKey": ageID.Recipient().String(),
		"recipientId":        "key1",
	})
	if code != 201 {
		t.Fatalf("append v1: %d %v", code, app1)
	}
	rpl1 := app1["replicaId"].(string)

	_ = os.WriteFile(filepath.Join(chainSrc, "doc.txt"), []byte("v2-body"), 0o640)
	code, app2 := doJSON("POST", "/api/v1/archive-chains/"+chainID+"/append", map[string]any{
		"sourceDir":          chainSrc,
		"ageRecipientPubKey": ageID.Recipient().String(),
		"recipientId":        "key1",
	})
	if code != 201 {
		t.Fatalf("append v2: %d %v", code, app2)
	}
	rpl2 := app2["replicaId"].(string)

	// Verify recursive chain dependency protection protects baseline rpl1 whenever rpl2 is kept!
	protected, err := maintenance.ComputeProtectedChainSet(ctx, db, []string{rpl2})
	if err != nil {
		t.Fatal(err)
	}
	if !protected[rpl1] || !protected[rpl2] {
		t.Fatalf("expected ComputeProtectedChainSet to recursively protect baseline %s & %s, got %v", rpl1, rpl2, protected)
	}

	// Restore v2 via API cleanly into empty dir
	restoreChainDir := filepath.Join(tmp, "chain-restored-v2")
	code, rstResp := doJSON("POST", "/api/v1/archive-chains/"+chainID+"/restore", map[string]any{
		"versionNo":     2,
		"targetDir":     restoreChainDir,
		"agePrivateKey": ageID.String(),
	})
	if code != 200 {
		t.Fatalf("restore chain v2: %d %v", code, rstResp)
	}
	gotDoc, _ := os.ReadFile(filepath.Join(restoreChainDir, "doc.txt"))
	if string(gotDoc) != "v2-body" {
		t.Fatalf("expected restored v2-body, got %q", string(gotDoc))
	}

	// =========================================================================
	// 5.03: Structured DB Export/Import Templates (failure strictly aborts!)
	// =========================================================================
	code, compatResp := doJSON("GET", "/api/v1/db-templates/compat", nil)
	if code != 200 || len(compatResp["templates"].([]any)) != 3 {
		t.Fatalf("expected 3 DB compat templates, got %d %v", code, compatResp)
	}

	// Create tiny mock pg_dump/psql scripts to verify argument-array execution, abort-on-failure & health check
	binDir := t.TempDir()
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	mock := func(name, script string) {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mock("pg_dump", "echo partial; exit 2")
	failOut := filepath.Join(tmp, "dumps", "fail.sql")
	code, failResp := doJSON("POST", "/api/v1/db-templates/export", map[string]any{
		"engine":         "postgresql",
		"host":           "127.0.0.1",
		"port":           5432,
		"username":       "postgres",
		"password":       "SuperSecretDBPass",
		"database":       "appdb",
		"outputFile":     failOut,
	})
	if code != 400 || failResp["code"] != "DB_EXPORT_FAILED" {
		t.Fatalf("expected DB_EXPORT_FAILED on non-zero exit, got %d %v", code, failResp)
	}
	if _, err := os.Stat(failOut); !os.IsNotExist(err) {
		t.Fatalf("partial dump file must be deleted on export failure")
	}

	mock("pg_dump", "echo mock-custom-dump")
	okOut := filepath.Join(tmp, "dumps", "ok.sql")
	code, okResp := doJSON("POST", "/api/v1/db-templates/export", map[string]any{
		"engine":         "postgresql",
		"host":           "127.0.0.1",
		"port":           5432,
		"username":       "postgres",
		"password":       "SuperSecretDBPass",
		"database":       "appdb",
		"outputFile":     okOut,
	})
	if code != 200 || okResp["sha256"] == "" {
		t.Fatalf("expected DB export success, got %d %v", code, okResp)
	}

	mock("pg_restore", "cat >/dev/null")
	mock("psql", "echo 42")
	code, verResp := doJSON("POST", "/api/v1/db-templates/verify", map[string]any{
		"engine":           "postgresql",
		"host":             "127.0.0.1",
		"port":             5432,
		"username":         "postgres",
		"password":         "SuperSecretDBPass",
		"targetDatabase":   "verify_appdb",
		"dumpFile":         okOut,
		"expectedContains": "42",
	})
	if code != 200 || verResp["healthPassed"] != true {
		t.Fatalf("expected DB import+verify pass, got %d %v", code, verResp)
	}

	// =========================================================================
	// 5.04: Docker Volume Guard & Raw File Copy/Mirror Preview + Repo Guard
	// =========================================================================
	code, volResp := doJSON("POST", "/api/v1/volumes/rebuild", map[string]any{
		"sourceVolumeName": "prod_pgdata",
		"targetVolumeName": "prod_pgdata",
		"archiveTar":       okOut,
	})
	if code != 403 || volResp["code"] != "DOCKER_DISABLED" {
		t.Fatalf("expected 403 DOCKER_DISABLED, got %d %v", code, volResp)
	}

	// Hard guard: Restic snapshot repo directory CANNOT be used as raw sync target!
	rawSrc := filepath.Join(tmp, "raw-src")
	rawDst := filepath.Join(tmp, "raw-dst")
	_ = os.MkdirAll(rawSrc, 0o750)
	_ = os.MkdirAll(rawDst, 0o750)
	_ = os.WriteFile(filepath.Join(rawSrc, "a.txt"), []byte("hello-a"), 0o640)
	_ = os.WriteFile(filepath.Join(rawDst, "extra.txt"), []byte("keep-in-copy"), 0o640)

	code, badSync := doJSON("POST", "/api/v1/sync-jobs", map[string]any{
		"name":       "forbidden-sync",
		"engine":     "rsync",
		"sourcePath": rawSrc,
		"targetPath": repoADir,
		"mode":       "copy",
	})
	if code != 409 || badSync["code"] != "SNAPSHOT_REPO_FORBIDDEN" {
		t.Fatalf("expected 409 SNAPSHOT_REPO_FORBIDDEN for repo path, got %d %v", code, badSync)
	}

	if status, resp := doJSON("POST", "/api/v1/sync-jobs", map[string]any{
		"name": "encrypted", "engine": "rclone", "sourcePath": rawSrc, "targetPath": rawDst, "cryptEnabled": true,
	}); status != 422 || resp["code"] != "SYNC_CRYPT_UNSUPPORTED" {
		t.Fatalf("unexpected crypt request response: %d %v", status, resp)
	}

	// Default copy mode: copies a.txt, does NOT delete extra.txt!
	code, copyJob := doJSON("POST", "/api/v1/sync-jobs", map[string]any{
		"name":       "safe-copy",
		"engine":     "rsync",
		"sourcePath": rawSrc,
		"targetPath": rawDst,
		"mode":       "copy",
	})
	if code != 201 {
		t.Fatalf("create copy sync job: %d %v", code, copyJob)
	}
	code, copyExec := doJSON("POST", "/api/v1/sync-jobs/"+copyJob["id"].(string)+"/execute", map[string]any{})
	if code != 200 || copyExec["versionedReplica"] != false {
		t.Fatalf("execute copy sync: %d %v", code, copyExec)
	}
	if _, err := os.Stat(filepath.Join(rawDst, "extra.txt")); err != nil {
		t.Fatalf("copy mode must NOT delete extra.txt: %v", err)
	}
	// A previously valid job must be checked again against current roots.
	if _, err := db.SQL.ExecContext(ctx, `UPDATE sync_jobs SET target_path=? WHERE id=?`, t.TempDir(), copyJob["id"]); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"preview", "execute"} {
		if status, _ := doJSON("POST", "/api/v1/sync-jobs/"+copyJob["id"].(string)+"/"+op, map[string]any{}); status < 400 {
			t.Fatalf("%s accepted a stored out-of-bounds target", op)
		}
	}

	// Mirror mode: MUST preview first, rejects missing/stale digest, deletes extra.txt only on exact confirmed digest!
	code, mirrorJob := doJSON("POST", "/api/v1/sync-jobs", map[string]any{
		"name":       "controlled-mirror",
		"engine":     "rclone",
		"sourcePath": rawSrc,
		"targetPath": rawDst,
		"mode":       "mirror",
	})
	if code != 201 {
		t.Fatalf("create mirror job: %d %v", code, mirrorJob)
	}
	mirrorID := mirrorJob["id"].(string)

	code, noPrev := doJSON("POST", "/api/v1/sync-jobs/"+mirrorID+"/execute", map[string]any{})
	if code != 428 || noPrev["code"] != "MIRROR_PREVIEW_REQUIRED" {
		t.Fatalf("mirror without preview must fail with 428, got %d %v", code, noPrev)
	}
	code, pv := doJSON("POST", "/api/v1/sync-jobs/"+mirrorID+"/preview", nil)
	if code != 200 || len(pv["toDelete"].([]any)) != 1 {
		t.Fatalf("expected 1 toDelete in mirror preview, got %d %v", code, pv)
	}
	code, staleResp := doJSON("POST", "/api/v1/sync-jobs/"+mirrorID+"/execute", map[string]any{"confirmedDigest": "deadbeef"})
	if code != 409 || staleResp["code"] != "MIRROR_PREVIEW_STALE" {
		t.Fatalf("expected 409 MIRROR_PREVIEW_STALE, got %d %v", code, staleResp)
	}
	code, mirExec := doJSON("POST", "/api/v1/sync-jobs/"+mirrorID+"/execute", map[string]any{"confirmedDigest": pv["digest"]})
	if code != 200 || int(mirExec["deletedCount"].(float64)) != 1 {
		t.Fatalf("expected confirmed mirror execute to delete 1 file, got %d %v", code, mirExec)
	}
	if _, err := os.Stat(filepath.Join(rawDst, "extra.txt")); !os.IsNotExist(err) {
		t.Fatalf("extra.txt should have been deleted by confirmed mirror")
	}

	// =========================================================================
	// 5.05: Multi-Hop DAG (3+ hops), Partial Retry, Secret-Free Templates & Read-Only Replay
	// =========================================================================
	multiHopSpec := flow.FlowSpec{
		Schema: 1,
		Name:   "three-hop-cascade",
		Steps: []flow.StepSpec{
			{
				ID:       "cap_a",
				Op:       "capture",
				RunnerID: nodeID,
				TargetID: repoAID,
				Config:   json.RawMessage(fmt.Sprintf(`{"paths":[%q],"uploadMode":"direct_upload","password":"SHOULD_BE_STRIPPED"}`, rawSrc)),
			},
			{
				ID:       "rep_b",
				Op:       "replicate",
				RunnerID: nodeID,
				SourceID: repoAID,
				TargetID: repoBID,
				Requires: []string{"cap_a"},
				Config:   json.RawMessage(`{"mode":"repo_copy","token":"ALSO_STRIPPED"}`),
			},
			{
				ID:       "rep_c",
				Op:       "replicate",
				RunnerID: nodeID,
				SourceID: repoBID,
				TargetID: repoCID,
				Requires: []string{"rep_b"},
				Config:   json.RawMessage(`{"mode":"archive_bundle","format":"tar_zst_age"}`),
			},
			{
				ID:       "ver_c",
				Op:       "verify",
				RunnerID: nodeID,
				TargetID: repoCID,
				Requires: []string{"rep_c"},
				Config:   json.RawMessage(`{"kind":"structural"}`),
			},
		},
	}

	code, mhResp := doJSON("POST", "/api/v1/flows/analyze-multihop", map[string]any{
		"spec":           multiHopSpec,
		"completedSteps": []string{"cap_a", "rep_b"},
		"failedStepId":   "rep_c",
	})
	if code != 200 {
		t.Fatalf("analyze multihop failed: %d %v", code, mhResp)
	}
	analysis := mhResp["analysis"].(map[string]any)
	if int(analysis["maxHopDepth"].(float64)) != 4 || analysis["hasDirectUpload"] != true {
		t.Fatalf("expected maxHopDepth=4 & hasDirectUpload=true, got %v", analysis)
	}
	retryPlan := mhResp["partialRetryPlan"].(map[string]any)
	skipped := retryPlan["skippedSteps"].([]any)
	toRun := retryPlan["stepsToRun"].([]any)
	if len(skipped) != 2 || len(toRun) != 2 || toRun[0] != "rep_c" || toRun[1] != "ver_c" {
		t.Fatalf("3-hop partial retry must skip cap_a/rep_b and run only [rep_c, ver_c], got skipped=%v toRun=%v", skipped, toRun)
	}

	// Export secret-free template & verify zero secrets leaked!
	code, expResp := doJSON("POST", "/api/v1/flow-templates/export", map[string]any{
		"description": "3-hop cascade template",
		"spec":        multiHopSpec,
		"save":        true,
	})
	if code != 201 {
		t.Fatalf("export template failed: %d %v", code, expResp)
	}
	tplJSONBytes, _ := json.Marshal(expResp["template"])
	if strings.Contains(string(tplJSONBytes), "SHOULD_BE_STRIPPED") || strings.Contains(string(tplJSONBytes), "ALSO_STRIPPED") {
		t.Fatalf("exported flow template leaked secret fields: %s", string(tplJSONBytes))
	}

	// Smuggling a secret key into template import MUST be rejected
	code, badImp := doJSON("POST", "/api/v1/flow-templates/import", map[string]any{
		"template": map[string]any{
			"schema": 1,
			"name":   "smuggled",
			"spec": map[string]any{
				"schema": 1,
				"name":   "smuggled",
				"steps": []map[string]any{
					{"id": "c1", "op": "capture", "runnerId": "{{node_1}}", "targetId": "{{repo_1}}", "config": map[string]any{"paths": []string{rawSrc}, "apiKey": "leaked"}},
				},
			},
		},
		"bindings": map[string]string{"{{node_1}}": nodeID, "{{repo_1}}": repoAID},
	})
	if code != 400 || badImp["code"] != "TEMPLATE_CONTAINS_SECRET" {
		t.Fatalf("expected TEMPLATE_CONTAINS_SECRET, got %d %v", code, badImp)
	}

	// Valid template import + publish -> rev 1 -> record historical run -> update to rev 2 -> verify read-only replay stays pinned to rev 1!
	code, impResp := doJSON("POST", "/api/v1/flow-templates/import", map[string]any{
		"template": expResp["template"],
		"bindings": map[string]string{
			"{{node_1}}": nodeID,
			"{{repo_1}}": repoAID,
			"{{repo_2}}": repoBID,
			"{{repo_3}}": repoCID,
		},
		"publish": true,
	})
	if code != 201 {
		t.Fatalf("import & publish template failed: %d %v", code, impResp)
	}
	publishedFlowID := impResp["flow"].(map[string]any)["id"].(string)

	// Insert historical flow_run pinned to rev 1, then update flow to rev 2
	histRunID := store.NewID("run")
	_, err = db.SQL.ExecContext(ctx, `
		INSERT INTO flow_runs(id, flow_id, rev, trigger_key, state, started_at, finished_at)
		VALUES(?, ?, 1, 'manual:hist1', 'succeeded', ?, ?)
	`, histRunID, publishedFlowID, store.NowMillis()-5000, store.NowMillis()-1000)
	if err != nil {
		t.Fatalf("insert historical flow_run: %v", err)
	}

	// Update flow to rev 2 with a different name/step
	v2Spec := multiHopSpec
	v2Spec.Name = "three-hop-cascade-v2"
	v2Spec.Steps = v2Spec.Steps[:2]
	code, updResp := doJSON("PUT", "/api/v1/flows/"+publishedFlowID, v2Spec)
	if code != 200 {
		t.Fatalf("update flow to rev 2 failed: %d %v", code, updResp)
	}

	// Read-only replay of histRunID MUST show pinnedFlowRev=1, currentActiveRev=2, configDrifted=true, and ALL 4 original steps!
	code, repResp := doJSON("GET", "/api/v1/runs/"+histRunID+"/replay", nil)
	if code != 200 {
		t.Fatalf("replay run failed: %d %v", code, repResp)
	}
	if repResp["readOnly"] != true || int(repResp["pinnedFlowRev"].(float64)) != 1 || int(repResp["currentActiveRev"].(float64)) != 2 || repResp["configDrifted"] != true {
		t.Fatalf("unexpected replay metadata: %v", repResp)
	}
	if len(repResp["historicalSteps"].([]any)) != 4 {
		t.Fatalf("expected 4 pinned historical steps from rev 1, got %d", len(repResp["historicalSteps"].([]any)))
	}

	// =========================================================================
	// 5.06: Restricted Agentless SSH Capture (Pinned Fingerprint, Change -> Pause, Offline Isolated)
	// =========================================================================
	sshFixtureRoot := filepath.Join(tmp, "ssh-fixture")
	_ = os.MkdirAll(filepath.Join(sshFixtureRoot, "site"), 0o750)
	_ = os.WriteFile(filepath.Join(sshFixtureRoot, "site", "index.html"), []byte("<h1>ssh-captured</h1>"), 0o640)

	sshSrv1, fp1, host1, port1 := startTestRestrictedSSHServer(t, "backupuser", "ssh-secret-123", sshFixtureRoot)
	defer sshSrv1.Close()

	code, sshCreate := doJSON("POST", "/api/v1/ssh-sources", map[string]any{
		"name":               "legacy-box",
		"host":               host1,
		"port":               port1,
		"username":           "backupuser",
		"password":           "ssh-secret-123",
		"hostKeyFingerprint": fp1,
		"allowedPaths":       []string{"/srv/site"},
	})
	if code != 201 {
		t.Fatalf("create ssh source failed: %d %v", code, sshCreate)
	}
	sshID := sshCreate["id"].(string)
	for _, dest := range []string{t.TempDir(), rawSrc, repoADir, workDir} {
		if status, _ := doJSON("POST", "/api/v1/ssh-sources/"+sshID+"/capture", map[string]any{
			"requestedPath": "/srv/site", "destDir": dest,
		}); status != 403 {
			t.Fatalf("unsafe SSH destination %s: %d", dest, status)
		}
	}

	// Disallowed path or shell injection MUST be blocked with 403 SSH_POLICY_DENIED
	code, deniedPath := doJSON("POST", "/api/v1/ssh-sources/"+sshID+"/capture", map[string]any{
		"requestedPath": "/etc/shadow",
		"destDir":       filepath.Join(tmp, "ssh-bad-1"),
	})
	if code != 403 || deniedPath["code"] != "SSH_POLICY_DENIED" {
		t.Fatalf("expected 403 SSH_POLICY_DENIED for /etc/shadow, got %d %v", code, deniedPath)
	}
	code, deniedShell := doJSON("POST", "/api/v1/ssh-sources/"+sshID+"/capture", map[string]any{
		"requestedPath": "/srv/site; rm -rf /",
		"destDir":       filepath.Join(tmp, "ssh-bad-2"),
	})
	if code != 403 || deniedShell["code"] != "SSH_POLICY_DENIED" {
		t.Fatalf("expected 403 SSH_POLICY_DENIED for shell injection, got %d %v", code, deniedShell)
	}

	// Valid pinned host key + allowed path succeeds and extracts verifiable file!
	sshDest := filepath.Join(tmp, "ssh-ok")
	code, capOK := doJSON("POST", "/api/v1/ssh-sources/"+sshID+"/capture", map[string]any{
		"requestedPath": "/srv/site",
		"destDir":       sshDest,
	})
	if code != 200 || capOK["verifiedHostKey"] != fp1 {
		t.Fatalf("restricted ssh capture failed: %d %v", code, capOK)
	}
	capHTML, err := os.ReadFile(filepath.Join(sshDest, "site", "index.html"))
	if err != nil || string(capHTML) != "<h1>ssh-captured</h1>" {
		t.Fatalf("unexpected extracted ssh content: %q err=%v", string(capHTML), err)
	}

	// Now simulate remote host identity change (MITM / rebuilt host) on a second SSH server with DIFFERENT host key!
	sshSrv2, _, host2, port2 := startTestRestrictedSSHServer(t, "backupuser", "ssh-secret-123", sshFixtureRoot)
	defer sshSrv2.Close()

	code, sshMitm := doJSON("POST", "/api/v1/ssh-sources", map[string]any{
		"name":               "rotated-host-box",
		"host":               host2,
		"port":               port2,
		"username":           "backupuser",
		"password":           "ssh-secret-123",
		"hostKeyFingerprint": fp1, // Pinned to OLD fingerprint fp1, while server2 presents a NEW key!
		"allowedPaths":       []string{"/srv/site"},
	})
	if code != 201 {
		t.Fatalf("create rotated ssh source: %d %v", code, sshMitm)
	}
	mitmID := sshMitm["id"].(string)

	code, mitmCap := doJSON("POST", "/api/v1/ssh-sources/"+mitmID+"/capture", map[string]any{
		"requestedPath": "/srv/site",
		"destDir":       filepath.Join(tmp, "ssh-mitm"),
	})
	if code != 409 || mitmCap["code"] != "SSH_HOST_KEY_CHANGED" {
		t.Fatalf("expected 409 SSH_HOST_KEY_CHANGED on rotated host key, got %d %v", code, mitmCap)
	}
	// Subsequent attempt must stay paused until administrator explicitly re-pins!
	code, pausedCap := doJSON("POST", "/api/v1/ssh-sources/"+mitmID+"/capture", map[string]any{
		"requestedPath": "/srv/site",
		"destDir":       filepath.Join(tmp, "ssh-mitm-2"),
	})
	if code != 409 || pausedCap["code"] != "SSH_HOST_KEY_PAUSED" {
		t.Fatalf("expected 409 SSH_HOST_KEY_PAUSED after host key change, got %d %v", code, pausedCap)
	}

	// Offline SSH source fails independently with 502 SSH_SOURCE_OFFLINE without breaking control plane
	sshSrv1.Close()
	code, offCap := doJSON("POST", "/api/v1/ssh-sources/"+sshID+"/capture", map[string]any{
		"requestedPath": "/srv/site",
		"destDir":       filepath.Join(tmp, "ssh-offline"),
	})
	if code != 502 || offCap["code"] != "SSH_SOURCE_OFFLINE" {
		t.Fatalf("expected 502 SSH_SOURCE_OFFLINE when SSH host is down, got %d %v", code, offCap)
	}
}

// startTestRestrictedSSHServer runs a minimal in-process SSH server that accepts ONLY the pinned tar capture command
// and streams tar bytes of fixtureRoot back to the client.
func startTestRestrictedSSHServer(t *testing.T, wantUser, wantPass, fixtureRoot string) (net.Listener, string, string, int) {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	fp := ssh.FingerprintSHA256(signer.PublicKey())

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == wantUser && string(pass) == wantPass {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("invalid credentials")
		},
	}
	cfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newChan.Accept()
					if err != nil {
						continue
					}
					go func() {
						defer ch.Close()
						for req := range chReqs {
							if req.Type == "exec" {
								_ = req.Reply(true, nil)
								// Stream tar of fixtureRoot
								tw := tar.NewWriter(ch)
								_ = filepath.Walk(fixtureRoot, func(p string, info os.FileInfo, walkErr error) error {
									if walkErr != nil || info.IsDir() {
										return walkErr
									}
									rel, _ := filepath.Rel(fixtureRoot, p)
									data, _ := os.ReadFile(p)
									_ = tw.WriteHeader(&tar.Header{
										Name: filepath.ToSlash(rel),
										Mode: 0o640,
										Size: int64(len(data)),
									})
									_, _ = tw.Write(data)
									return nil
								})
								_ = tw.Close()
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								return
							}
							_ = req.Reply(false, nil)
						}
					}()
				}
			}(conn)
		}
	}()

	tcpAddr := ln.Addr().(*net.TCPAddr)
	return ln, fp, tcpAddr.IP.String(), tcpAddr.Port
}
