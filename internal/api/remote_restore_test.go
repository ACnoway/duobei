package api_test

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/protocol"
	"github.com/ACnoway/duobei/internal/store"
)

func newRestorePanel(t *testing.T) (*capturePanel, string, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	privateDir := func(name string) string {
		t.Helper()
		dir := filepath.Join(base, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	cfg := agent.Config{EnableRestore: true, StateDir: privateDir("state"), WorkDir: privateDir("work"),
		AllowedRestores: []string{privateDir("destination")}}
	if runtime.GOOS == "windows" && !agent.ProbeCapabilities(t.Context(), cfg).RestoreReceive {
		t.Skip("temporary directory ACL does not allow a private restore grant")
	}
	p := newCapturePanel(t, cfg)
	var local store.Node
	p.request(t, "POST", "/api/v1/nodes/local", "", nil, 201, &local)
	if !local.IsLocal || local.ID == "" || local.ID == p.node {
		t.Fatal("expected distinct local and remote nodes")
	}
	return p, local.ID, filepath.Dir(p.tls.CAFile)
}

func TestRemoteRestoreBrowse(t *testing.T) {
	p, localID, localRoot := newRestorePanel(t)
	remoteRoot := p.cfg.AllowedRestores[0]
	stop := p.connect(t, nil)

	// The embedded node doesn't opt in to receiving WSS transfers. Its local
	// restore grants must still be visible to the destination picker.
	var nodes struct{ Items []store.Node }
	p.request(t, "GET", "/api/v1/nodes", "", nil, 200, &nodes)
	grants := map[string][]string{}
	for _, n := range nodes.Items {
		var caps agent.Capabilities
		if err := json.Unmarshal(n.CapabilitiesJSON, &caps); err != nil {
			t.Fatal(err)
		}
		grants[n.ID] = caps.AllowedRestores
	}
	if !slices.Equal(grants[localID], []string{localRoot}) || !slices.Equal(grants[p.node], []string{remoteRoot}) {
		t.Fatalf("unexpected node restore grants: %v", grants)
	}

	const path = "/api/v1/restore-locations/browse"
	browse := func(node, root, dir, query string, status int, empty bool, names ...string) {
		t.Helper()
		var result struct {
			Items            []string
			Empty, Truncated bool
		}
		p.request(t, "POST", path, "", map[string]string{
			"targetNodeId": node, "root": root, "directory": dir, "query": query,
		}, status, &result)
		if status == 200 && (result.Items == nil || !slices.Equal(result.Items, names) || result.Empty != empty || result.Truncated) {
			t.Fatalf("browse %s %q query %q: %+v, want %v empty=%v", node, dir, query, result, names, empty)
		}
	}
	for _, tc := range []struct{ node, root, name string }{{p.node, remoteRoot, "Remote"}, {localID, localRoot, "Local"}} {
		for _, dir := range []string{tc.name, ".hidden", "occupied/.hidden"} {
			if err := os.MkdirAll(filepath.Join(tc.root, "folders", dir), 0700); err != nil {
				t.Fatal(err)
			}
		}
		browse(tc.node, tc.root, "folders", "", 200, false, tc.name, "occupied")
		browse(tc.node, tc.root, "folders", "OCC", 200, false, "occupied")
		browse(tc.node, tc.root, "folders/"+tc.name, "", 200, true)
		browse(tc.node, tc.root, "folders/occupied", "", 200, false) // hidden, but not empty
		browse(tc.node, tc.root, "folders/.hidden", "", 0, false)
	}
	client := p.ts.Client()
	jar := client.Jar
	client.Jar = nil
	browse(p.node, remoteRoot, "folders", "", 401, false)
	client.Jar = jar
	csrf := p.csrf
	p.csrf = ""
	browse(p.node, remoteRoot, "folders", "", 403, false)
	p.csrf = csrf
	browse(p.node, localRoot, "folders", "", 0, false)
	browse(localID, remoteRoot, "folders", "", 0, false)
	browse("", localRoot, "folders", "", 0, false)
	browse("unknown", localRoot, "folders", "", 0, false)
	var owner string
	if err := p.db.SQL.QueryRow(`SELECT owner_id FROM nodes WHERE id=?`, p.node).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	gw := p.srv.Gateway()
	if _, err := gw.RestoreDestination(t.Context(), "other-owner", p.node); err == nil {
		t.Fatal("accepted foreign device")
	}
	pinned, err := gw.RestoreDestination(t.Context(), owner, p.node)
	if err != nil || pinned == nil {
		t.Fatal("failed to pin online device")
	}
	stop()
	browse(p.node, remoteRoot, "folders", "", 0, false)
	browse(p.node, localRoot, "folders", "", 0, false)
	p.connect(t, nil)
	browse(p.node, remoteRoot, "folders", "OCC", 200, false, "occupied")
	if _, err := pinned.Command(t.Context(), protocol.RestoreCommand{Action: "check", TargetDir: filepath.Join(remoteRoot, "new")}); err == nil {
		t.Fatal("old session reused after reconnect")
	}
	if _, err := p.db.SQL.Exec(`UPDATE enrollments SET allowed_roles_json='["source"]' WHERE node_id=?`, p.node); err != nil {
		t.Fatal(err)
	}
	browse(p.node, remoteRoot, "folders", "", 0, false)
}

func TestRemoteRestoreWholeSnapshot(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not installed")
	}
	p, _, panelRoot := newRestorePanel(t)
	remoteRoot := p.cfg.AllowedRestores[0]
	const password = "panel-restic-credential-canary"
	credentials := []string{password, base64.StdEncoding.EncodeToString([]byte(password))}
	p.private = append(p.private, credentials...)

	// Back up relative paths so the expected snapshot layout is independent of
	// the drive and temporary directory. Cross a WSS chunk boundary mid-file.
	src, repo := t.TempDir(), filepath.Join(panelRoot, "repo")
	large := make([]byte, protocol.RestoreChunkSize+137)
	rand.Read(large)
	files := map[string][]byte{"note.txt": []byte(captureData), "nested/large.bin": large}
	if err := os.Mkdir(filepath.Join(src, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(src, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init"}, {"backup", "."}} {
		cmd := exec.CommandContext(t.Context(), "restic", args...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "RESTIC_REPOSITORY="+repo, "RESTIC_PASSWORD="+password, "RESTIC_CACHE_DIR="+t.TempDir())
		if out, err := cmd.CombinedOutput(); err != nil {
			p.checkPrivate(t, out)
			t.Fatalf("restic %v: %v\n%s", args, err, out)
		}
	}
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	var imported struct{ Repository store.Repository }
	p.request(t, "POST", "/api/v1/repositories/imports", "", map[string]string{
		"name": "Restore fixture", "locator": repo, "password": password,
	}, 201, &imported)
	repoID := imported.Repository.ID
	var snaps struct{ Items []store.Replica }
	p.request(t, "GET", "/api/v1/repositories/"+repoID+"/snapshots", "", nil, 200, &snaps)
	if len(snaps.Items) != 1 || snaps.Items[0].Locator == "" {
		t.Fatal("expected one imported snapshot")
	}
	restore := func(dir string, status int) string {
		t.Helper()
		var res struct{ JobID string }
		p.request(t, "POST", "/api/v1/restores", "", map[string]string{
			"targetNodeId": p.node, "repoId": repoID, "snapshotId": snaps.Items[0].Locator, "targetDir": dir,
		}, status, &res)
		return res.JobID
	}

	stop := p.connect(t, nil)
	target := filepath.Join(remoteRoot, "restored")
	jobID := restore(target, 202)
	if jobID == "" {
		t.Fatal("missing restore job ID")
	}
	waitCapture(t, 60*time.Second, "remote restore", func() bool {
		var job store.Job
		p.request(t, "GET", "/api/v1/jobs/"+jobID, "", nil, 200, &job)
		var payload struct{ TargetNodeID, TargetDir string }
		if job.ID != jobID || job.Kind != "restore" || json.Unmarshal(job.PayloadJSON, &payload) != nil || payload.TargetNodeID != p.node || payload.TargetDir != target {
			t.Fatal("restore job lost the selected remote destination")
		}
		if job.State == "failed" {
			t.Fatalf("remote restore failed: %s", job.ErrorJSON)
		}
		return job.State == "succeeded"
	})
	// Reusing the now non-empty target must fail before dispatch. A path that
	// would be valid on the panel must never be interpreted as a local restore.
	restore(target, 0)
	panelOnly := filepath.Join(panelRoot, "panel-only")
	for _, bad := range []any{nil, "", "unknown"} {
		p.request(t, "POST", "/api/v1/restores", "", map[string]any{
			"targetNodeId": bad, "repoId": repoID, "snapshotId": snaps.Items[0].Locator, "targetDir": panelOnly,
		}, 0, nil)
	}
	restore(panelOnly, 0)
	stop()
	offline := filepath.Join(remoteRoot, "offline")
	restore(offline, 0)
	restore(panelOnly, 0)
	for _, dir := range []string{panelOnly, offline} {
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatalf("refused restore touched %q: %v", dir, err)
		}
	}
	for name, want := range files {
		path := filepath.Join(target, name)
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("expected restored regular file %q: %v", name, err)
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("restored bytes differ for %q: %v", name, err)
		}
	}
	var count int
	if err := p.db.SQL.QueryRow(`SELECT count(*) FROM jobs WHERE kind='restore'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected only the successful restore job, got %d: %v", count, err)
	}
	var records string
	if err := p.db.SQL.QueryRow(`SELECT group_concat(data) FROM (
		SELECT payload_json AS data FROM events UNION ALL SELECT action || resource || decision FROM audit
		UNION ALL SELECT payload_json || coalesce(result_json,'') || coalesce(error_json,'') FROM jobs)`).Scan(&records); err != nil {
		t.Fatal(err)
	}
	p.checkPrivate(t, []byte(records))

	// The destination agent has an identity, but no repository credentials.
	if err := filepath.WalkDir(p.cfg.StateDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		for _, secret := range credentials {
			if bytes.Contains(data, []byte(secret)) {
				t.Fatal("panel repository credential persisted on the agent")
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
