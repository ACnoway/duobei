//go:build !windows

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

func TestManagedCloud(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	v := vault.New(db, filepath.Join(root, "master.key"))
	if err := v.InitAuto(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = db.SQL.Exec(`INSERT INTO users(id,login,password_hash) VALUES ('a','alice','-'),('b','bob','-');
 INSERT INTO nodes(id,owner_id,name,public_key,capabilities_json,is_local) VALUES ('local','a','local',X'01','{}',1)`)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{db: db, vault: v}
	reload := func() {
		s.restic = engine.NewResticEngine()
		s.restic.RcloneRoots = []string{"legacy:backup"}
		if err := s.restic.LoadCloud(ctx, db, v); err != nil {
			t.Fatal(err)
		}
	}
	reload()
	t.Setenv("PATH", root)
	t.Setenv("RCLONE_CONFIG", "unexpected.conf")
	t.Setenv("RCLONE_S3_ENDPOINT", "unexpected")
	const script = `#!/bin/sh
set -eu
case "$*" in *private*|*fake-key*) exit 1;; esac
[ "$RCLONE_CONFIG" = /dev/null ] && [ -z "${RCLONE_S3_ENDPOINT-}" ] || exit 2
[ "$RCLONE_CONFIG_HOME_TYPE" = s3 ]
[ "$RCLONE_CONFIG_HOME_ACCESS_KEY_ID" = fake-key ]
[ "$RCLONE_CONFIG_HOME_PROVIDER" = AWS ]
[ "$RCLONE_CONFIG_HOME_REGION" = us-east-1 ]
case "$RCLONE_CONFIG_HOME_SECRET_ACCESS_KEY" in
 private-reject) echo private-reject >&2; exit 1;;
 private-first|private-second) ;;
 *) exit 1;;
esac
case "$1" in
 lsf) ;;
 lsjson) echo '[{"Path":"site","IsDir":true}]';;
 about) echo '{"free":1024}';;
 *) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(root, "rclone"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	call := func(actor, method string, handler http.HandlerFunc, data any, want int) string {
		t.Helper()
		b, _ := json.Marshal(data)
		req := httptest.NewRequestWithContext(context.WithValue(ctx, ctxSessionKey{}, &auth.Session{UserID: actor}), method, "/", strings.NewReader(string(b)))
		w := httptest.NewRecorder()
		handler(w, req)
		raw := w.Body.String()
		if w.Code != want || strings.Contains(raw, "private-") || strings.Contains(raw, "fake-key") {
			t.Fatalf("unexpected %d: %s", w.Code, raw)
		}
		return raw
	}
	c := engine.CloudConfig{Name: "home", Provider: "aws", Region: "us-east-1", Folder: "bucket/backups", User: "fake-key", Secret: "private-reject"}
	call("b", "POST", s.handleSaveCloud, c, 403)
	call("a", "POST", s.handleSaveCloud, c, 422)
	if len(s.restic.ManagedRoots("a")) != 0 {
		t.Fatal("probe failure persisted")
	}
	for _, folder := range []string{"bucket/..", "bucket/a\nb", "bucket/a:c", "bucket/--,cmd=run"} {
		bad := c
		bad.Folder = folder
		if !strings.Contains(call("a", "POST", s.handleSaveCloud, bad, 422), "网盘类型") {
			t.Fatal("accepted unsafe folder")
		}
	}
	c.Secret = "private-first"
	if !strings.Contains(call("a", "POST", s.handleSaveCloud, c, 200), c.Root()) {
		t.Fatal("connection not returned")
	}
	call("a", "POST", s.handleSaveCloud, c, 409)
	call("a", "POST", s.handleCreateCredential, map[string]string{"kind": vault.CloudKind, "secret": "fake-key"}, 422)
	var id string
	if err := db.SQL.QueryRow(`SELECT id FROM credentials WHERE kind=?`, vault.CloudKind).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := v.DecryptCredential(ctx, id); err == nil {
		t.Fatal("cloud credential reused as password")
	}
	c.Secret = "private-reject"
	call("a", "PUT", s.handleSaveCloud, c, 422)
	if b, err := v.DecryptCloud(ctx, id); err != nil || !strings.Contains(string(b), "private-first") {
		t.Fatal("failed rotation replaced credentials")
	}
	c.Secret = "private-second"
	call("a", "PUT", s.handleSaveCloud, c, 200)
	reload()
	if b, err := v.DecryptCloud(ctx, id); err != nil || !strings.Contains(string(b), "private-second") {
		t.Fatal("rotation not persisted")
	}
	locator := "rclone:" + c.Root() + "/site"
	if _, err := s.repositoryLocator("b", locator); err == nil {
		t.Fatal("foreign connection")
	}
	if _, err := s.repositoryLocator("a", locator); err != nil {
		t.Fatal(err)
	}
	if err := s.restic.CheckRemote(locator + "/child"); err == nil {
		t.Fatal("accepted nested repository")
	}
	browse := map[string]string{"kind": "rclone", "root": c.Root()}
	call("b", "POST", s.handleBrowseRepositoryLocation, browse, 403)
	if !strings.Contains(call("a", "POST", s.handleBrowseRepositoryLocation, browse, 200), "site") {
		t.Fatal("missing folder")
	}
	v.Lock()
	call("a", "POST", s.handleBrowseRepositoryLocation, browse, 422)
	call("a", "POST", s.handleSaveCloud, c, 423)
	call("a", "POST", s.handleInstallRclone, nil, 423)
}
