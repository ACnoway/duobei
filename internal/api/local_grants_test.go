package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
)

func TestLocalGrants(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), ctxSessionKey{}, &auth.Session{UserID: "a"})
	db, err := store.Open(ctx, filepath.Join(base, "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.SQL.Exec(`INSERT INTO users(id,login,password_hash) VALUES ('a','alice','-');
		INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json,is_local) VALUES ('local','a','local',X'01','{}',1)`)
	if err != nil {
		t.Fatal(err)
	}
	state, src, disk := filepath.Join(base, "state"), filepath.Join(base, "src"), filepath.Join(base, "disk")
	if _, err := agent.LoadOrCreateIdentity(state); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{src, disk} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := agent.Config{StateDir: state, WorkDir: filepath.Join(disk, "private"), AllowedRepos: []string{filepath.Join(base, "default")}}
	s := &Server{db: db, agentCfg: cfg, restic: engine.NewResticEngine()}
	browse := func(kind, root string, want int) {
		t.Helper()
		data, _ := json.Marshal(map[string]string{"kind": kind, "root": root})
		req := httptest.NewRequestWithContext(ctx, "POST", "/", strings.NewReader(string(data)))
		w := httptest.NewRecorder()
		s.handleBrowseRepositoryLocation(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: %d, want %d", kind, root, w.Code, want)
		}
	}
	browse("local", disk, 403)
	browse("source", src, 403)
	for _, bad := range []string{".", base, state, filepath.Join(base, "missing"), db.Path} {
		if agent.SetLocalGrant(state, "repo", bad, false) == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	for kind, p := range map[string]string{"source": src, "repo": disk} {
		if err := agent.SetLocalGrant(state, kind, p, false); err != nil {
			t.Fatal(err)
		}
	}
	browse("source", src, 200)
	browse("local", disk, 200)
	browse("local", src, 403)
	browse("source", disk, 403)
	path := filepath.Join(disk, "new", "repo")
	if got, err := s.repositoryDestination(ctx, "a", path, false); err != nil || path != got || cfg.CheckLocalRepo(path) != nil {
		t.Fatalf("expected new target %s: %s %v", path, got, err)
	}
	for _, p := range []string{src, cfg.WorkDir, disk, filepath.Join(cfg.WorkDir, "subdir")} {
		if _, err := s.repositoryDestination(ctx, "a", p, false); err == nil {
			t.Fatalf("accepted protected or unauthorized target: %s", p)
		}
	}
	if err := os.Rename(disk, disk+"-offline"); err != nil {
		t.Fatal(err)
	}
	if os.Symlink(src, disk) == nil {
		browse("local", disk, 403)
		if err := os.Remove(disk); err != nil {
			t.Fatal(err)
		}
	}
	if cfg.CheckLocalRepo(path) == nil {
		t.Fatal("missing disk still authorized")
	}
	if err := agent.SetLocalGrant(state, "repo", disk, true); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(disk+"-offline", disk); err != nil {
		t.Fatal(err)
	}
	browse("local", disk, 403)
	if cfg.CheckLocalRepo(path) == nil || !slices.Equal(cfg.RepositoryRoots(), cfg.AllowedRepos) {
		t.Fatal("revoke did not restore static policy")
	}
	browse("source", src, 200)
}
