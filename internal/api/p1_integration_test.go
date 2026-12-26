package api_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/api"
	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

func TestP1EndToEndBackupAndReadOnlyImport(t *testing.T) {
	testRepositoryRoundTrip(t, false)
}

func TestRcloneRepositoryRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone not installed")
	}
	testRepositoryRoundTrip(t, true)
}

func testRepositoryRoundTrip(t *testing.T, cloud bool) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not installed in this environment")
	}

	ctx := context.Background()
	root := t.TempDir()
	srcDir := filepath.Join(root, "sources", "site")
	repoRoot := filepath.Join(root, "repos")
	restoreRoot := filepath.Join(root, "restores")
	workDir := filepath.Join(root, "work")
	_ = os.MkdirAll(filepath.Join(srcDir, "uploads", "文档"), 0o755)
	_ = os.MkdirAll(repoRoot, 0o755)
	_ = os.MkdirAll(restoreRoot, 0o755)
	_ = os.MkdirAll(workDir, 0o755)

	// Prepare SQLite WAL DB + Chinese filename fixture
	dbPath := filepath.Join(srcDir, "app.db")
	siteDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open fixture sqlite: %v", err)
	}
	_, _ = siteDB.Exec(`PRAGMA journal_mode=WAL; CREATE TABLE notes(id INTEGER PRIMARY KEY, body TEXT); INSERT INTO notes VALUES(1, 'hello-duobei-p1');`)
	_ = os.WriteFile(filepath.Join(srcDir, "uploads", "文档", "说明.txt"), []byte("中文备份测试\n"), 0o644)

	// Initialize external legacy Restic repo before starting panel
	legacyRepo := filepath.Join(repoRoot, "legacy-repo")
	_ = os.MkdirAll(legacyRepo, 0o755)
	runRestic := func(args ...string) {
		cmd := exec.Command("restic", args...)
		cmd.Env = append(os.Environ(), "RESTIC_REPOSITORY="+legacyRepo, "RESTIC_PASSWORD=legacy-pass-123", "RESTIC_CACHE_DIR="+filepath.Join(workDir, "legacy-cache"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restic %v failed: %v\n%s", args, err, string(out))
		}
	}
	runRestic("init")
	legacySrc := filepath.Join(root, "legacy-src")
	_ = os.MkdirAll(legacySrc, 0o755)
	_ = os.WriteFile(filepath.Join(legacySrc, "old.txt"), []byte("legacy-v1"), 0o644)
	runRestic("backup", legacySrc)

	// Boot panel dependencies
	db, err := store.Open(ctx, filepath.Join(root, "server.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	v := vault.New(db, filepath.Join(root, "keys", "master.key"))
	authSvc := auth.NewService(db, filepath.Join(root, "setup.token"))
	setupTok, _, err := authSvc.EnsureSetupToken(ctx)
	if err != nil {
		t.Fatalf("EnsureSetupToken: %v", err)
	}

	agentCfg := agent.Config{
		StateDir:        filepath.Join(root, "agent"),
		WorkDir:         workDir,
		AllowedSources:  []string{filepath.Join(root, "sources")},
		AllowedRepos:    []string{repoRoot},
		AllowedRestores: []string{restoreRoot},
	}
	resticEng := engine.NewResticEngine()
	managedRepoPath := filepath.Join(repoRoot, "managed-repo")
	legacyLocator := legacyRepo
	if cloud {
		// A private alias exercises Restic's real Rclone subprocess, without a cloud account.
		config := filepath.Join(root, "rclone.conf")
		if err := os.WriteFile(config, []byte("[duobeifixture]\ntype = alias\nremote = "+root+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("RCLONE_CONFIG", config)
		resticEng.RcloneRoots = []string{"duobeifixture:repos"}
		agentCfg.AllowedRepos = nil
		legacyLocator = "rclone:duobeifixture:repos/legacy-repo"
		managedRepoPath = "rclone:duobeifixture:repos/managed-repo"
	}
	runner := scheduler.NewRunner(db, v, resticEng, agentCfg)
	srv := api.NewServer(db, authSvc, v, resticEng, runner, agentCfg, nil)

	var cookie *http.Cookie
	var csrf string
	doReq := func(method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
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
		for k, val := range headers {
			req.Header.Set(k, val)
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// 1. Setup admin (and reject second setup)
	rr := doReq("POST", "/api/v1/setup", map[string]any{
		"setupToken": setupTok,
		"login":      "admin",
		"password":   "AdminPass123!",
		"vaultMode":  "auto",
	}, nil)
	if rr.Code != http.StatusCreated {
		t.Fatalf("setup failed: %d %s", rr.Code, rr.Body.String())
	}
	for _, c := range rr.Result().Cookies() {
		if c.Name == "duobei_session" {
			cookie = c
		}
	}
	var setupResp map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &setupResp)
	csrf, _ = setupResp["csrfToken"].(string)

	rr2 := doReq("POST", "/api/v1/setup", map[string]any{"setupToken": setupTok, "login": "admin2", "password": "AdminPass123!"}, nil)
	if rr2.Code != http.StatusConflict {
		t.Fatalf("expected 409 on second setup, got %d", rr2.Code)
	}

	browse := func(kind, root, dir, query string, headers map[string]string) *httptest.ResponseRecorder {
		return doReq("POST", "/api/v1/repository-locations/browse", map[string]string{
			"kind": kind, "root": root, "directory": dir, "query": query,
		}, headers)
	}
	if resp := browse("local", repoRoot, "", "", nil); resp.Code != http.StatusForbidden {
		t.Fatalf("unexpected access before enabling local node: %d", resp.Code)
	}

	if resp := browse("source", filepath.Dir(srcDir), "", "", nil); resp.Code != http.StatusForbidden {
		t.Fatalf("source visible before enrollment: %d", resp.Code)
	}

	// 2. Enable local node twice (must be idempotent)
	rrNode1 := doReq("POST", "/api/v1/nodes/local", nil, nil)
	if rrNode1.Code != http.StatusCreated {
		t.Fatalf("enable local node failed: %d %s", rrNode1.Code, rrNode1.Body.String())
	}
	var node1 store.Node
	_ = json.Unmarshal(rrNode1.Body.Bytes(), &node1)

	rrNode2 := doReq("POST", "/api/v1/nodes/local", nil, nil)
	if rrNode2.Code != http.StatusOK {
		t.Fatalf("second enable local node failed: %d %s", rrNode2.Code, rrNode2.Body.String())
	}
	var node2 store.Node
	_ = json.Unmarshal(rrNode2.Body.Bytes(), &node2)
	if node1.ID != node2.ID {
		t.Fatalf("expected idempotent node ID, got %s vs %s", node1.ID, node2.ID)
	}

	t.Run("BrowseLocations", func(t *testing.T) {
		sources := filepath.Dir(srcDir)
		for _, bad := range [][2]string{{repoRoot, ""}, {srcDir, ""}, {sources, "../repos"}, {sources, "site/app.db"}} {
			if resp := browse("source", bad[0], bad[1], "", nil); resp.Code != http.StatusForbidden {
				t.Fatalf("unexpected source access: %v %d", bad, resp.Code)
			}
		}
		resp := browse("source", sources, "site", "", nil)
		var listing struct {
			SourcePath string
			Items      []string
		}
		if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &listing) != nil || listing.SourcePath != srcDir || len(listing.Items) != 1 || listing.Items[0] != "uploads" {
			t.Fatalf("source listing: %d %s", resp.Code, resp.Body)
		}
		kind, base := "local", repoRoot
		if cloud {
			kind, base = "rclone", "duobeifixture:repos"
		}
		if resp := browse(kind, base, "", "", map[string]string{"X-CSRF-Token": ""}); resp.Code != 403 {
			t.Fatalf("missing CSRF accepted: %d", resp.Code)
		}
		if resp := browse(kind, base+"/legacy-repo", "", "", nil); resp.Code != 403 {
			t.Fatalf("non-root accepted: %d", resp.Code)
		}
		if cloud {
			if resp := browse(kind, base, "legacy-repo", "", nil); resp.Code != 403 {
				t.Fatalf("nested remote accepted: %d", resp.Code)
			}
		}
		for i := range 202 {
			if err := os.Mkdir(filepath.Join(repoRoot, fmt.Sprintf("Folder-%03d", i)), 0700); err != nil {
				t.Fatal(err)
			}
		}
		for query, count := range map[string]int{"": 200, "LEGACY": 1, "folder-20": 2, "absent": 0} {
			resp := browse(kind, base, "", query, nil)
			var result struct {
				Items     []string
				Truncated bool
			}
			if resp.Code != 200 || resp.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(resp.Body.Bytes(), &result) != nil ||
				len(result.Items) != count || result.Truncated != (query == "") || (query == "LEGACY" && result.Items[0] != "legacy-repo") {
				t.Fatalf("browse %q failed: %d %s", query, resp.Code, resp.Body)
			}
		}
	})

	if cloud {
		locations := doReq("GET", "/api/v1/repository-locations", nil, nil)
		if locations.Code != 200 || !bytes.Contains(locations.Body.Bytes(), []byte(`"duobeifixture:repos"`)) {
			t.Fatalf("missing configured remote: %s", locations.Body)
		}
		missing := doReq("POST", "/api/v1/repositories/imports", map[string]string{"locator": managedRepoPath, "password": "fixture-only"}, nil)
		if _, err := os.Stat(filepath.Join(repoRoot, "managed-repo")); missing.Code != 422 || !os.IsNotExist(err) {
			t.Fatalf("missing repository import must not create a directory: %d, %v", missing.Code, err)
		}
		for target, want := range map[string]int{legacyLocator: 409, "rclone:other:repos/new": 403, "rclone:duobeifixture:repos/../other": 403} {
			resp := doReq("POST", "/api/v1/repositories", map[string]string{"locator": target, "password": "fixture-only"}, nil)
			if resp.Code != want {
				t.Fatalf("%s: want %d, got %d: %s", target, want, resp.Code, resp.Body)
			}
		}
	}

	// 3. Import legacy repo strictly read-only
	importLegacy := func() *httptest.ResponseRecorder {
		return doReq("POST", "/api/v1/repositories/imports", map[string]any{
			"name":     "Legacy Repo",
			"locator":  legacyLocator,
			"password": "legacy-pass-123",
		}, map[string]string{"Idempotency-Key": "imp-1"})
	}
	execSQL := func(t *testing.T, query string, args ...any) {
		t.Helper()
		if _, err := db.SQL.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	execSQL(t, `CREATE TRIGGER skip_snapshot BEFORE INSERT ON replicas BEGIN SELECT RAISE(IGNORE); END`)
	if failed := importLegacy(); failed.Code != http.StatusInternalServerError {
		t.Fatalf("expected import rollback: %d %s", failed.Code, failed.Body)
	}
	var leftovers int
	if err := db.SQL.QueryRow(`SELECT (SELECT count(*) FROM repositories) + (SELECT count(*) FROM credentials) +
		(SELECT count(*) FROM credential_versions) + (SELECT count(*) FROM batches) + (SELECT count(*) FROM request_keys WHERE key='imp-1')`).Scan(&leftovers); err != nil || leftovers != 0 {
		t.Fatalf("partial import: %d rows, %v", leftovers, err)
	}
	execSQL(t, `DROP TRIGGER skip_snapshot`)
	rrImp := importLegacy()
	if rrImp.Code != http.StatusCreated {
		t.Fatalf("import legacy repo failed: %d %s", rrImp.Code, rrImp.Body.String())
	}
	var impResp struct {
		Repository        store.Repository `json:"repository"`
		ImportedSnapshots int              `json:"importedSnapshots"`
	}
	_ = json.Unmarshal(rrImp.Body.Bytes(), &impResp)
	if impResp.Repository.CanWrite || impResp.Repository.CanMaintain || impResp.ImportedSnapshots != 1 {
		t.Fatalf("unexpected import result: %+v", impResp)
	}
	if !cloud {
		if resp := browse("local", repoRoot, "legacy-repo", "", nil); resp.Code != 403 {
			t.Fatalf("registered repository exposed: %d", resp.Code)
		}
	}
	if err := os.WriteFile(filepath.Join(legacySrc, "new.txt"), []byte("legacy-v2"), 0600); err != nil {
		t.Fatal(err)
	}
	runRestic("backup", legacySrc)
	t.Run("SnapshotRefresh", func(t *testing.T) {
		id := impResp.Repository.ID
		list := "/api/v1/repositories/" + id + "/snapshots"
		refresh := list + "/refresh"
		check := func(method, path string, headers map[string]string, status, count int) {
			t.Helper()
			rr := doReq(method, path, nil, headers)
			if rr.Code != status {
				t.Fatalf("%s %s: %d, want %d: %s", method, path, rr.Code, status, rr.Body)
			}
			if status == http.StatusOK {
				var result struct {
					Items []store.Replica `json:"items"`
				}
				if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil || len(result.Items) != count {
					t.Fatalf("expected %d items: %s", count, rr.Body)
				}
			}
		}
		check("GET", list+"?refresh=true", nil, 405, 0)
		check("HEAD", list+"?refresh=true", nil, 405, 0)
		check("POST", refresh, map[string]string{"X-CSRF-Token": ""}, 403, 0)
		check("GET", list, nil, 200, 1)
		execSQL(t, `INSERT INTO maintenance_holds VALUES(?,'test',0)`, id)
		check("POST", refresh, nil, 409, 0)
		execSQL(t, `DELETE FROM maintenance_holds WHERE holder_id='test'`)
		execSQL(t, `UPDATE repositories SET native_id='different' WHERE id=?`, id)
		check("POST", refresh, nil, 409, 0)
		execSQL(t, `UPDATE repositories SET native_id=? WHERE id=?`, *impResp.Repository.NativeID, id)
		execSQL(t, `CREATE TRIGGER fail_snapshot BEFORE INSERT ON replicas BEGIN SELECT RAISE(ABORT,'failure'); END`)
		check("POST", refresh, nil, 500, 0)
		execSQL(t, `DROP TRIGGER fail_snapshot`)
		check("GET", list, nil, 200, 1)
		check("POST", refresh, nil, 200, 2)
		check("POST", refresh, nil, 200, 2)
		if again := importLegacy(); again.Code != http.StatusCreated || again.Body.String() != rrImp.Body.String() {
			t.Fatalf("import replay changed result: %d %s", again.Code, again.Body)
		}
	})

	// 4. Create managed repo
	rrNew := doReq("POST", "/api/v1/repositories", map[string]any{
		"name":     "Managed Repo",
		"locator":  managedRepoPath,
		"password": "managed-pass-123",
	}, nil)
	if rrNew.Code != http.StatusCreated {
		t.Fatalf("create managed repo failed: %d %s", rrNew.Code, rrNew.Body.String())
	}
	var managedRepo store.Repository
	_ = json.Unmarshal(rrNew.Body.Bytes(), &managedRepo)

	// 5. Create flow with SQLite online capture & trigger manual run
	rrFlow := doReq("POST", "/api/v1/flows", map[string]any{
		"name": "Website Backup",
		"steps": []map[string]any{
			{
				"id":       "capture",
				"op":       "capture",
				"runnerId": node1.ID,
				"targetId": managedRepo.ID,
				"config": map[string]any{
					"paths":       []string{srcDir},
					"sqlite":      []string{dbPath},
					"consistency": "online",
				},
			},
		},
	}, nil)
	if rrFlow.Code != http.StatusCreated {
		t.Fatalf("create flow failed: %d %s", rrFlow.Code, rrFlow.Body.String())
	}
	var flowResp struct {
		Flow store.Flow `json:"flow"`
	}
	_ = json.Unmarshal(rrFlow.Body.Bytes(), &flowResp)

	rrRun := doReq("POST", "/api/v1/flows/"+flowResp.Flow.ID+"/runs", map[string]any{}, map[string]string{"Idempotency-Key": "run-1"})
	if rrRun.Code != http.StatusAccepted {
		t.Fatalf("trigger run failed: %d %s", rrRun.Code, rrRun.Body.String())
	}
	var runResp struct {
		JobID string `json:"jobId"`
		RunID string `json:"runId"`
	}
	_ = json.Unmarshal(rrRun.Body.Bytes(), &runResp)

	// Wait for async backup job
	waitJob := func(jobID string) store.Job {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			rj := doReq("GET", "/api/v1/jobs/"+jobID, nil, nil)
			var j store.Job
			_ = json.Unmarshal(rj.Body.Bytes(), &j)
			if j.State == "succeeded" || j.State == "failed" {
				return j
			}
			time.Sleep(150 * time.Millisecond)
		}
		t.Fatalf("job %s timed out", jobID)
		return store.Job{}
	}
	job := waitJob(runResp.JobID)
	if job.State != "succeeded" {
		t.Fatalf("backup job failed: %+v err=%s", job.State, string(job.ErrorJSON))
	}
	_ = siteDB.Close()

	// 6. List snapshots and restore to empty directory; also verify non-empty directory is rejected (409)
	rrSnaps := doReq("GET", "/api/v1/repositories/"+managedRepo.ID+"/snapshots", nil, nil)
	var snapList struct {
		Items []store.Replica `json:"items"`
	}
	_ = json.Unmarshal(rrSnaps.Body.Bytes(), &snapList)
	if len(snapList.Items) != 1 {
		t.Fatalf("expected 1 snapshot replica, got %d", len(snapList.Items))
	}

	nonEmpty := filepath.Join(restoreRoot, "non-empty")
	_ = os.MkdirAll(nonEmpty, 0o755)
	_ = os.WriteFile(filepath.Join(nonEmpty, "keep.txt"), []byte("do-not-overwrite"), 0o644)
	rrConflict := doReq("POST", "/api/v1/restores", map[string]any{
		"repoId":     managedRepo.ID,
		"snapshotId": snapList.Items[0].Locator,
		"targetDir":  nonEmpty,
	}, nil)
	if rrConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 for non-empty restore dir, got %d %s", rrConflict.Code, rrConflict.Body.String())
	}

	emptyRestore := filepath.Join(restoreRoot, "restored-v1")
	rrRest := doReq("POST", "/api/v1/restores", map[string]any{
		"repoId":     managedRepo.ID,
		"snapshotId": snapList.Items[0].Locator,
		"targetDir":  emptyRestore,
	}, nil)
	if rrRest.Code != http.StatusAccepted {
		t.Fatalf("start restore failed: %d %s", rrRest.Code, rrRest.Body.String())
	}
	var restResp struct {
		JobID string `json:"jobId"`
	}
	_ = json.Unmarshal(rrRest.Body.Bytes(), &restResp)
	rJob := waitJob(restResp.JobID)
	if rJob.State != "succeeded" {
		t.Fatalf("restore job failed: %s", string(rJob.ErrorJSON))
	}

	// Verify restored SQLite DB integrity & Chinese file
	var foundDB, foundCN bool
	_ = filepath.Walk(emptyRestore, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if filepath.Base(p) == "app.db" {
			foundDB = true
			rdb, err := sql.Open("sqlite", p+"?mode=ro")
			if err != nil {
				t.Fatalf("open restored db: %v", err)
			}
			defer rdb.Close()
			var ok, body string
			if err := rdb.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
				t.Fatalf("restored sqlite integrity check failed: %s %v", ok, err)
			}
			if err := rdb.QueryRow(`SELECT body FROM notes WHERE id=1`).Scan(&body); err != nil || body != "hello-duobei-p1" {
				t.Fatalf("restored sqlite content mismatch: %q %v", body, err)
			}
		}
		if filepath.Base(p) == "说明.txt" {
			foundCN = true
		}
		return nil
	})
	if !foundDB || !foundCN {
		t.Fatalf("restored artifacts missing: foundDB=%v foundCN=%v", foundDB, foundCN)
	}

	if cloud {
		if resp := doReq("PATCH", "/api/v1/repositories/"+managedRepo.ID+"/grants", map[string]bool{"canMaintain": true}, nil); resp.Code != 422 {
			t.Fatalf("unexpected remote maintenance grant: %d", resp.Code)
		}
		entries := doReq("GET", "/api/v1/replicas/"+snapList.Items[0].ID+"/entries", nil, nil)
		var listing engine.EntriesPage
		if entries.Code != 200 || json.Unmarshal(entries.Body.Bytes(), &listing) != nil {
			t.Fatalf("browse remote snapshot: %d %s", entries.Code, entries.Body)
		}
		var filePath string
		for _, item := range listing.Items {
			if item.Name == "说明.txt" {
				filePath = item.Path
			}
		}
		download := func() *httptest.ResponseRecorder {
			return doReq("POST", "/api/v1/downloads", map[string]string{"replicaId": snapList.Items[0].ID, "filePath": filePath}, nil)
		}
		if resp := download(); resp.Code != 200 || resp.Body.String() != "中文备份测试\n" {
			t.Fatalf("remote file mismatch: %d %s", resp.Code, resp.Body)
		}
		resticEng.RcloneRoots = nil
		if resp := download(); resp.Code != 403 {
			t.Fatalf("download after removing authorization: %d", resp.Code)
		}
		if resp := doReq("POST", "/api/v1/repositories/"+managedRepo.ID+"/snapshots/refresh", nil, nil); resp.Code != 403 {
			t.Fatalf("removed remote still available: %d", resp.Code)
		}
		return
	}

	t.Run("PinnedTaskScripts", func(t *testing.T) {
		if _, err := os.Stat("/bin/sh"); err != nil {
			t.Skip("needs /bin/sh")
		}
		post := func(path string, body any, want int) *httptest.ResponseRecorder {
			t.Helper()
			res := doReq("POST", "/api/v1/"+path, body, nil)
			if res.Code != want {
				t.Fatalf("%s: %d %s", path, res.Code, res.Body)
			}
			return res
		}
		create := func(phase string, exit int) string {
			body := fmt.Sprintf("echo $DUOBEI_HOOK_PHASE >> phases; echo private-output; exit %d", exit)
			resp := post("hooks", map[string]any{"name": phase, "phase": phase, "nodeId": node1.ID, "workdir": workDir, "body": body}, 201)
			var hook struct{ ID string }
			if err := json.Unmarshal(resp.Body.Bytes(), &hook); err != nil {
				t.Fatal(err)
			}
			return hook.ID
		}
		pre, postOK, final := create("pre", 0), create("post_success", 0), create("finally", 0)
		ref := func(id string) map[string]any { return map[string]any{"id": id, "rev": 1} }
		refs := map[string]any{"pre": ref(final), "post_success": ref(postOK), "finally": ref(final)}
		spec := map[string]any{"name": "hook test", "steps": []any{map[string]any{
			"id": "capture", "op": "capture", "runnerId": node1.ID, "targetId": managedRepo.ID,
			"config":   map[string]any{"paths": []string{srcDir}, "hooks": refs},
			"schedule": map[string]any{"trigger": "interval", "seconds": 3600},
		}}}
		post("flows/preview", spec, 422)
		post("flows", spec, 422)
		refs["pre"] = ref(pre)
		post("flows/preview", spec, 200)
		publish := func() store.Flow {
			resp := post("flows", spec, 201)
			var saved struct{ Flow store.Flow }
			if err := json.Unmarshal(resp.Body.Bytes(), &saved); err != nil {
				t.Fatal(err)
			}
			return saved.Flow
		}
		task := publish()
		post("hooks/"+pre+"/versions", map[string]any{"body": "exit 13"}, 201)
		post("flows/"+task.ID+"/runs", map[string]any{}, 422)
		if err := runner.SetCaptureEnabled(ctx, task.OwnerID, task.ID, 1, true, time.Now()); err == nil {
			t.Fatal("disabled scripts allowed scheduling")
		}
		enabled := agentCfg
		enabled.EnableScripts = true
		worker := scheduler.NewRunner(db, v, resticEng, enabled)
		check := func(f store.Flow, wantState, phases string, snapshots int) {
			t.Helper()
			marker := filepath.Join(workDir, "phases")
			if err := os.WriteFile(marker, nil, 0600); err != nil {
				t.Fatal(err)
			}
			started, err := worker.TriggerManualCapture(ctx, f.OwnerID, f.ID, "", "test")
			if err != nil {
				t.Fatal(err)
			}
			j := waitJob(started.JobID)
			got, err := os.ReadFile(marker)
			if err != nil || string(got) != phases || j.State != wantState {
				t.Fatalf("job=%s error=%s phases=%q err=%v", j.State, j.ErrorJSON, got, err)
			}
			var count int
			if err := db.SQL.QueryRow(`SELECT count(*) FROM batches WHERE capture_run=? AND complete=1`, started.StepRunID).Scan(&count); err != nil || count != snapshots {
				t.Fatalf("complete snapshots=%d: %v", count, err)
			}
			if err := db.SQL.QueryRow(`SELECT count(*) FROM hook_runs WHERE attempt_id=? AND hook_rev=1 AND output_excerpt=''`, started.AttemptID).Scan(&count); err != nil || count != bytes.Count(got, []byte("\n")) {
				t.Fatalf("script records=%d: %v", count, err)
			}
		}
		check(task, "succeeded", "pre\npost_success\nfinally\n", 1)
		refs["pre"] = ref(create("pre", 1))
		check(publish(), "failed", "pre\nfinally\n", 0)
		refs["pre"], refs["post_success"] = ref(pre), ref(create("post_success", 1))
		check(publish(), "failed", "pre\npost_success\nfinally\n", 1)
	})

	t.Run("ScheduledCaptureAndRestore", func(t *testing.T) {
		id := flowResp.Flow.ID
		path := "/api/v1/flows/" + id
		state := func(enabled bool, rev int, want int) {
			t.Helper()
			resp := doReq("PATCH", path+"/state", map[string]bool{"enabled": enabled}, map[string]string{"If-Match": fmt.Sprintf(`"v%d"`, rev)})
			if resp.Code != want {
				t.Fatalf("state %v: %d %s", enabled, resp.Code, resp.Body)
			}
		}
		state(true, 1, 422) // manual is not a clock
		spec := map[string]any{
			"name": "Website Backup", "defaults": map[string]any{"timezone": "Asia/Kolkata", "missed": "merge"},
			"steps": []map[string]any{{
				"id": "capture", "op": "capture", "runnerId": node1.ID, "targetId": managedRepo.ID,
				"config":   map[string]any{"paths": []string{srcDir}, "sqlite": []string{dbPath}},
				"schedule": map[string]any{"trigger": "interval", "seconds": 60},
			}},
		}
		publish := func() {
			t.Helper()
			if resp := doReq("PUT", path, spec, nil); resp.Code != 200 {
				t.Fatalf("publish: %d %s", resp.Code, resp.Body)
			}
		}
		publish()
		state(true, 1, 412)
		state(true, 2, 200)
		var details struct {
			Flow struct {
				Enabled  bool
				Defaults struct{ Timezone string }
			}
			Steps []store.FlowStep
		}
		resp := doReq("GET", path, nil, nil)
		if err := json.Unmarshal(resp.Body.Bytes(), &details); err != nil || !details.Flow.Enabled || details.Flow.Defaults.Timezone != "Asia/Kolkata" || len(details.Steps) != 1 || details.Steps[0].NextAt == nil || !bytes.Contains(details.Steps[0].Schedule, []byte(`"seconds":60`)) {
			t.Fatalf("schedule not returned: %s", resp.Body)
		}
		at := *details.Steps[0].NextAt
		state(true, 2, 200)
		checkClock := func(want int64, blocked bool) {
			t.Helper()
			var next int64
			var hasError bool
			if err := db.SQL.QueryRow(`SELECT next_at, dispatch_error IS NOT NULL FROM step_schedules WHERE flow_id=? AND rev=2`, id).Scan(&next, &hasError); err != nil || next != want || hasError != blocked {
				t.Fatalf("next=%d blocked=%v err=%v, want %d/%v", next, hasError, err, want, blocked)
			}
		}
		tick := func(ms int64) {
			t.Helper()
			if err := runner.DispatchDueCaptures(ctx, time.UnixMilli(ms)); err != nil {
				t.Fatal(err)
			}
		}
		tick(at - 1)
		checkClock(at, false)
		if err := srv.SetPaused(ctx, true, "test"); err != nil {
			t.Fatal(err)
		}
		tick(at)
		checkClock(at, false)
		if err := srv.SetPaused(ctx, false, ""); err != nil {
			t.Fatal(err)
		}
		v.Lock()
		tick(at)
		checkClock(at, false)
		if err := v.LoadAndTryUnlock(ctx); err != nil || !v.IsUnlocked() {
			t.Fatalf("reopen vault: %v", err)
		}
		for _, change := range []struct {
			deny, allow string
			args        []any
		}{
			{`UPDATE repositories SET can_write=0 WHERE id=?`, `UPDATE repositories SET can_write=1 WHERE id=?`, []any{managedRepo.ID}},
			{`UPDATE nodes SET is_local=0 WHERE id=?`, `UPDATE nodes SET is_local=1 WHERE id=?`, []any{node1.ID}},
			{`INSERT INTO maintenance_holds VALUES(?,'test',0)`, `DELETE FROM maintenance_holds WHERE repo_id=?`, []any{managedRepo.ID}},
			{`CREATE TRIGGER fail_capture BEFORE INSERT ON jobs WHEN NEW.kind='capture' BEGIN SELECT RAISE(ABORT,'injected'); END`, `DROP TRIGGER fail_capture`, nil},
		} {
			apply := func(query string) {
				if _, err := db.SQL.Exec(query, change.args...); err != nil {
					t.Fatal(err)
				}
			}
			apply(change.deny)
			tick(at)
			checkClock(at, true)
			apply(change.allow)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "scheduled.txt"), []byte("second version"), 0600); err != nil {
			t.Fatal(err)
		}
		// Two simultaneous scans after an outage must produce a single real snapshot.
		cutoff := time.UnixMilli(at + 100*60_000 + 777)
		errs := make(chan error, 2)
		for range 2 {
			go func() { errs <- runner.DispatchDueCaptures(ctx, cutoff) }()
		}
		for range 2 {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		checkClock(at+101*60_000, false)
		var jobID string
		if err := db.SQL.QueryRow(`SELECT j.id FROM jobs j JOIN flow_runs f ON f.id=j.ref_id WHERE f.flow_id=? AND f.trigger_key=?`, id, fmt.Sprintf("schedule:2:%d", at)).Scan(&jobID); err != nil {
			t.Fatal(err)
		}
		state(false, 2, 200)
		tick(at + 102*60_000)
		if j := waitJob(jobID); j.State != "succeeded" {
			t.Fatalf("scheduled backup: %s", j.ErrorJSON)
		}
		var replica string
		var count int
		if err := db.SQL.QueryRow(`SELECT count(*),min(r.id) FROM replicas r JOIN batches b ON b.id=r.batch_id JOIN step_runs s ON s.id=b.capture_run WHERE s.flow_id=? AND s.rev=2 AND b.complete=1`, id).Scan(&count, &replica); err != nil || count != 1 {
			t.Fatalf("scheduled replicas=%d: %v", count, err)
		}
		dest := filepath.Join(restoreRoot, "scheduled")
		resp = doReq("POST", "/api/v1/restores", map[string]any{"repoId": managedRepo.ID, "replicaId": replica, "targetDir": dest}, nil)
		var restore struct{ JobID string }
		if resp.Code != 202 || json.Unmarshal(resp.Body.Bytes(), &restore) != nil || waitJob(restore.JobID).State != "succeeded" {
			t.Fatalf("scheduled restore: %s", resp.Body)
		}
		found := false
		err := filepath.Walk(dest, func(p string, info os.FileInfo, err error) error {
			if err == nil && info.Name() == "scheduled.txt" {
				data, readErr := os.ReadFile(p)
				found = string(data) == "second version"
				return readErr
			}
			return err
		})
		if err != nil || !found {
			t.Fatalf("scheduled file missing: %v", err)
		}
		state(true, 2, 200)
		publish()
		var enabled bool
		if err := db.SQL.QueryRow(`SELECT enabled FROM flows WHERE id=?`, id).Scan(&enabled); err != nil || enabled {
			t.Fatalf("new version inherited activation: %v", err)
		}

		// A fresh runner must discover an overdue persisted schedule without a manual tick.
		state(true, 3, 200)
		if _, err := db.SQL.Exec(`UPDATE step_schedules SET next_at=? WHERE flow_id=? AND rev=3`, store.NowMillis()-1000, id); err != nil {
			t.Fatal(err)
		}
		restarted := scheduler.NewRunner(db, v, resticEng, agentCfg)
		clockCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); restarted.RunCaptureClock(clockCtx) }()
		defer func() { stop(); <-done }()
		deadline := time.Now().Add(10 * time.Second)
		for {
			err := db.SQL.QueryRow(`SELECT j.id FROM jobs j JOIN flow_runs f ON f.id=j.ref_id WHERE f.flow_id=? AND f.rev=3`, id).Scan(&jobID)
			if err == nil {
				break
			}
			if err != sql.ErrNoRows || time.Now().After(deadline) {
				t.Fatalf("restart dispatch: %v", err)
			}
			time.Sleep(25 * time.Millisecond)
		}
		if j := waitJob(jobID); j.State != "succeeded" {
			t.Fatalf("restart capture: %s", j.ErrorJSON)
		}
		state(false, 3, 200)
	})

	copyBranches := func(t *testing.T, useCloud bool) {
		const remoteRoot = "duobeicopy:repos"
		if useCloud {
			if _, err := exec.LookPath("rclone"); err != nil {
				t.Skip("rclone not installed")
			}
			config := filepath.Join(root, "copy-rclone.conf")
			if err := os.WriteFile(config, []byte("[duobeicopy]\ntype = alias\nremote = "+root+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("RCLONE_CONFIG", config)
			resticEng.RcloneRoots = []string{remoteRoot}
			defer func() { resticEng.RcloneRoots = nil }()
		}
		newRepo := func(name string) store.Repository {
			t.Helper()
			locator := filepath.Join(repoRoot, name)
			if useCloud {
				locator = filepath.Join(repoRoot, "mixed-"+name)
			}
			if useCloud && name == "first" {
				locator = "rclone:" + remoteRoot + "/copy-target"
			}
			resp := doReq("POST", "/api/v1/repositories", map[string]string{
				"name": name, "locator": locator, "password": "fixture-" + name,
			}, nil)
			var repo store.Repository
			if resp.Code != 201 || json.Unmarshal(resp.Body.Bytes(), &repo) != nil || repo.ID == "" {
				t.Fatalf("create target: %s", resp.Body)
			}
			return repo
		}
		first, second := newRepo("first"), newRepo("second")
		branch := func(id, target string) map[string]any {
			return map[string]any{"id": id, "runnerId": node1.ID, "op": "replicate", "sourceId": managedRepo.ID,
				"targetId": target, "requires": []string{"take"}, "config": map[string]string{"obligation": "every"},
				"schedule": map[string]string{"trigger": "on_success", "select": "all"}}
		}
		a, b := branch("a", first.ID), branch("b", second.ID)
		spec := map[string]any{"name": "two branches", "steps": []map[string]any{a, b, {
			"op": "capture", "id": "take", "runnerId": node1.ID, "targetId": managedRepo.ID,
			"config": map[string]any{"paths": []string{srcDir}}, "schedule": map[string]any{"trigger": "interval", "seconds": 3600},
		}}}
		publish := func(want int) string {
			t.Helper()
			r := doReq("POST", "/api/v1/flows", spec, nil)
			var out struct{ Flow store.Flow }
			if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &out) != nil {
				t.Fatalf("publish: %d %s", r.Code, r.Body)
			}
			r = doReq("PATCH", "/api/v1/flows/"+out.Flow.ID+"/state", map[string]bool{"enabled": true}, nil)
			if r.Code != want {
				t.Fatalf("enable: %d %s", r.Code, r.Body)
			}
			return out.Flow.ID
		}
		b["requires"] = []string{"a"}
		publish(422)
		b["requires"] = []string{"take"}
		b["targetId"] = first.ID
		publish(422)
		b["targetId"] = second.ID
		b["config"] = map[string]string{"mode": "archive"}
		publish(422)
		delete(b, "config") // legacy immediate defaults
		a["schedule"] = map[string]any{"trigger": "interval", "seconds": 600, "select": "all", "selectionWindow": "previous_day"}
		publish(422) // never reinterpret a rolling prototype window
		a["schedule"].(map[string]any)["selectionWindow"] = "since_previous"
		for _, invalid := range []int{-1, 4} {
			spec["defaults"] = map[string]int{"copyRetries": invalid}
			if r := doReq("POST", "/api/v1/flows/preview", spec, nil); r.Code != 422 || !bytes.Contains(r.Body.Bytes(), []byte("INVALID_COPY_RETRIES")) {
				t.Fatalf("unexpected retry validation: %d %s", r.Code, r.Body)
			}
		}
		spec["defaults"] = map[string]int{"copyRetries": 3}
		if useCloud {
			checkRoot := func(want bool) {
				t.Helper()
				var list struct {
					Items []struct {
						ID                string
						RcloneRootAllowed *bool
					}
				}
				resp := doReq("GET", "/api/v1/repositories", nil, nil)
				if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &list) != nil {
					t.Fatal("repository list unavailable")
				}
				for _, repo := range list.Items {
					if repo.ID == first.ID && repo.RcloneRootAllowed != nil && *repo.RcloneRootAllowed == want {
						return
					}
				}
				t.Fatalf("missing rcloneRootAllowed=%v", want)
			}
			resticEng.RcloneRoots = nil
			checkRoot(false)
			publish(422)
			resticEng.RcloneRoots = []string{remoteRoot}
			checkRoot(true)
		}
		id := publish(200)
		count := func(query string, want int) {
			t.Helper()
			var n int
			if err := db.SQL.QueryRow(query, id).Scan(&n); err != nil || n != want {
				t.Fatalf("%s: got %d want %d: %v", query, n, want, err)
			}
		}
		count(`SELECT count(*) FROM step_schedules WHERE flow_id=? AND next_at IS NOT NULL AND step_id<>'take'`, 1)
		// Only this schedule is due. Do not allow a caller to forge the clock prefix.
		if r := doReq("POST", "/api/v1/flows/"+id+"/runs", map[string]string{"triggerKey": "schedule:1:10"}, nil); r.Code == 202 {
			t.Fatal("accepted forged schedule")
		}
		execSQL(t, `UPDATE step_schedules SET next_at=? WHERE flow_id=? AND step_id='take'`, store.NowMillis()-10, id)
		if err := runner.DispatchDueCaptures(ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
		var job string
		if err := db.SQL.QueryRow(`SELECT j.id FROM jobs j JOIN flow_runs f ON f.id=j.ref_id WHERE f.flow_id=?`, id).Scan(&job); err != nil {
			t.Fatal(err)
		}
		if j := waitJob(job); j.State != "succeeded" {
			t.Fatalf("capture: %s", j.ErrorJSON)
		}
		count(`SELECT count(*) FROM deliveries WHERE flow_id=? AND required=1 AND state='pending' AND step_id='b'`, 1)
		count(`SELECT count(*) FROM deliveries WHERE flow_id=? AND required=1 AND state='waiting_window' AND step_id='a'`, 1)
		var batch, input string
		if err := db.SQL.QueryRow(`SELECT batch_id,source_replica_id FROM deliveries WHERE flow_id=? LIMIT 1`, id).Scan(&batch, &input); err != nil {
			t.Fatal(err)
		}
		restarted := scheduler.NewRunner(db, v, resticEng, agentCfg)
		scan := func() {
			t.Helper()
			errs := make(chan error, 2)
			for range 2 {
				go func() { errs <- restarted.DispatchDueCopies(ctx) }()
			}
			for range 2 {
				if err := <-errs; err != nil {
					t.Fatal(err)
				}
			}
		}
		wait := func(step, state string) {
			t.Helper()
			deadline := time.Now().Add(30 * time.Second)
			for {
				var got string
				if err := db.SQL.QueryRow(`SELECT state FROM deliveries WHERE flow_id=? AND step_id=?`, id, step).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got == state {
					return
				}
				if got != "transferring" || time.Now().After(deadline) {
					t.Fatalf("%s: got %s want %s", step, got, state)
				}
				time.Sleep(30 * time.Millisecond)
			}
		}
		path := "/api/v1/flows/" + id + "/state"
		if doReq("PATCH", path, map[string]bool{"enabled": false}, nil).Code != 200 {
			t.Fatal("pause")
		}
		scan()
		count(`SELECT count(*) FROM flow_runs WHERE flow_id=?`, 1)
		for _, repo := range []string{managedRepo.ID, second.ID} {
			if r := doReq("POST", "/api/v1/repositories/"+repo+"/detach", nil, nil); r.Code != 409 {
				t.Fatalf("detach during pending copy: %d %s", r.Code, r.Body)
			}
		}
		if doReq("PATCH", path, map[string]bool{"enabled": true}, nil).Code != 200 {
			t.Fatal("resume")
		}
		execSQL(t, `INSERT INTO maintenance_holds VALUES(?,'busy',1)`, second.ID)
		var clocks struct{ Steps []store.FlowStep }
		status := doReq("GET", "/api/v1/flows/"+id, nil, nil)
		if status.Code != 200 || json.Unmarshal(status.Body.Bytes(), &clocks) != nil || len(clocks.Steps) != 3 || clocks.Steps[0].WaitingCopies != 1 || clocks.Steps[0].NextAt == nil {
			t.Fatalf("timed copy status: %s", status.Body)
		}
		at := time.UnixMilli(*clocks.Steps[0].NextAt)
		if err := restarted.DispatchDueCaptures(ctx, at); err != nil {
			t.Fatal(err)
		}
		count(`SELECT count(*) FROM step_schedules WHERE flow_id=? AND dispatch_error IS NOT NULL`, 0)
		scan()
		wait("a", "waiting_window")
		if err := restarted.EvaluateDueCopyWindows(ctx, at); err != nil {
			t.Fatal(err)
		}
		wait("a", "pending")
		execSQL(t, `UPDATE repositories SET can_write=0 WHERE id=?`, first.ID)
		scan()
		count(`SELECT count(*) FROM flow_runs WHERE flow_id=?`, 1)
		execSQL(t, `UPDATE repositories SET can_write=1 WHERE id=?`, first.ID)
		if useCloud {
			// Restart without the remote allowlist. The claim must roll back, not consume an attempt.
			denied := scheduler.NewRunner(db, v, engine.NewResticEngine(), agentCfg)
			if err := denied.DispatchDueCopies(ctx); err != nil {
				t.Fatal(err)
			}
			wait("a", "pending")
			count(`SELECT count(*) FROM flow_runs WHERE flow_id=?`, 1)
			if r := doReq("POST", "/api/v1/replications", map[string]string{"batchId": batch, "sourceRepoId": managedRepo.ID, "targetRepoId": first.ID}, nil); r.Code != 422 {
				t.Fatalf("ad hoc upload: %d %s", r.Code, r.Body)
			}
		}
		scan()
		wait("a", "verified")
		if useCloud {
			// Restore the copied snapshot via the normal API, not from the local source.
			var snapshot string
			if err := db.SQL.QueryRow(`SELECT p.locator FROM replicas p JOIN deliveries d ON d.output_id=p.id
                WHERE d.flow_id=? AND d.batch_id=? AND p.repo_id=? AND p.state='verified'`, id, batch, first.ID).Scan(&snapshot); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(restoreRoot, "from-rclone-copy")
			resp := doReq("POST", "/api/v1/restores", map[string]string{"repoId": first.ID, "snapshotId": snapshot, "targetDir": dest}, nil)
			var started struct{ JobID string }
			if resp.Code != 202 || json.Unmarshal(resp.Body.Bytes(), &started) != nil {
				t.Fatalf("cloud restore: %d %s", resp.Code, resp.Body)
			}
			if j := waitJob(started.JobID); j.State != "succeeded" {
				t.Fatalf("cloud restore: %s", j.ErrorJSON)
			}
			var found bool
			if err := filepath.Walk(dest, func(path string, info os.FileInfo, err error) error {
				if err != nil {
					return err
				}
				if info.Name() == "说明.txt" {
					data, err := os.ReadFile(path)
					found = string(data) == "中文备份测试\n"
					return err
				}
				return nil
			}); err != nil || !found {
				t.Fatalf("restored cloud file: found=%v err=%v", found, err)
			}
		}
		wait("b", "pending")
		execSQL(t, `DELETE FROM maintenance_holds WHERE holder_id='busy'`)
		request := map[string]any{"flowId": id, "flowRev": 1, "stepId": "b", "batchId": batch, "sourceRepoId": managedRepo.ID, "targetRepoId": second.ID, "mode": "online", "retryFailedOnly": true}
		if r := doReq("POST", "/api/v1/replications", request, nil); r.Code != 409 {
			t.Fatalf("retried a pending copy: %d %s", r.Code, r.Body)
		}
		// A lost mount must not initialize a replacement destination or arm a retry.
		if err := os.Rename(second.Locator, second.Locator+".away"); err != nil {
			t.Fatal(err)
		}
		scan()
		wait("b", "failed")
		if _, err := os.Stat(second.Locator); !os.IsNotExist(err) {
			t.Fatalf("missing target recreated: %v", err)
		}
		if err := os.Rename(second.Locator+".away", second.Locator); err != nil {
			t.Fatal(err)
		}
		scan()
		count(`SELECT count(*) FROM flow_runs WHERE flow_id=? AND trigger_key LIKE 'on_success:%'`, 2)
		count(`SELECT count(*) FROM deliveries WHERE flow_id=? AND retry_at IS NOT NULL`, 0)
		var details struct{ Steps []store.FlowStep }
		resp := doReq("GET", "/api/v1/flows/"+id, nil, nil)
		if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &details) != nil || len(details.Steps) != 3 || details.Steps[1].StepID != "b" || details.Steps[1].FailedCopies != 1 {
			t.Fatalf("failed delivery count: %s", resp.Body)
		}
		// Removing the branch must not hide the old version's pinned failure.
		spec["steps"] = spec["steps"].([]map[string]any)[2:]
		if r := doReq("PUT", "/api/v1/flows/"+id, spec, map[string]string{"If-Match": `"v1"`}); r.Code != 200 {
			t.Fatalf("republish: %d %s", r.Code, r.Body)
		}
		failures := "/api/v1/flows/" + id + "/failed-copies"
		var page struct{ Items []scheduler.ReplicationSpec }
		resp = doReq("GET", failures, nil, nil)
		if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &page) != nil || len(page.Items) != 1 {
			t.Fatalf("failed copies: %d %s", resp.Code, resp.Body)
		}
		item := page.Items[0]
		if item.FlowRev != 1 || item.StepID != "b" || item.BatchID != batch || item.SourceRepoID != managedRepo.ID || item.TargetRepoID != second.ID {
			t.Fatalf("pinned failure: %+v", item)
		}
		request["flowRev"] = 2
		if r := doReq("POST", "/api/v1/replications", request, nil); r.Code != 409 {
			t.Fatalf("wrong revision: %d %s", r.Code, r.Body)
		}
		request["flowRev"] = 1
		request["mode"] = "archive"
		if r := doReq("POST", "/api/v1/replications", request, nil); r.Code != 409 {
			t.Fatalf("changed mode: %d %s", r.Code, r.Body)
		}
		request["mode"] = "online"
		if r := doReq("POST", "/api/v1/replications", request, nil); r.Code != 200 {
			t.Fatalf("retry: %d %s", r.Code, r.Body)
		}
		if r := doReq("POST", "/api/v1/replications", request, nil); r.Code != 409 {
			t.Fatalf("duplicate retry: %d %s", r.Code, r.Body)
		}
		if r := doReq("GET", failures, nil, nil); r.Code != 200 || !bytes.Contains(r.Body.Bytes(), []byte(`"items":[]`)) {
			t.Fatalf("stale failures: %d %s", r.Code, r.Body)
		}
		count(`SELECT count(*) FROM batches WHERE flow_id=?`, 1)
		count(`SELECT count(*) FROM deliveries WHERE flow_id=? AND state='verified' AND output_id IS NOT NULL`, 2)
		var n int
		if err := db.SQL.QueryRow(`SELECT count(*) FROM step_inputs WHERE batch_id=? AND replica_id=?`, batch, input).Scan(&n); err != nil || n != 3 {
			t.Fatalf("pinned inputs: %d %v", n, err)
		}
	}
	t.Run("AutomaticCopyBranches", func(t *testing.T) { copyBranches(t, false) })
	t.Run("AutomaticRcloneCopy", func(t *testing.T) { copyBranches(t, true) })
}
