package agent

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ACnoway/duobei/internal/protocol"
)

func restoreConfig(t *testing.T) (Config, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, state := filepath.Join(base, "destination"), filepath.Join(base, "state")
	for _, dir := range []string{root, state} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		setRestoreTestAccess(t, dir, true)
	}
	return Config{EnableRestore: true, AllowedRestores: []string{root}, StateDir: state}, root
}

func TestRestoreGrants(t *testing.T) {
	cfg, root := restoreConfig(t)
	cfg.AllowedRestores = append(cfg.AllowedRestores, root, cfg.StateDir, filepath.Join(root, "missing"), ".", filepath.Dir(root))
	cfg.EnableRestore = false
	if len(cfg.restoreRoots()) != 0 {
		t.Fatal("default-on restore")
	}
	cfg.EnableRestore = true
	if got := cfg.restoreRoots(); !slices.Equal(got, []string{root}) {
		t.Fatalf("wrong grants %q", got)
	}
	for _, protect := range []func(*Config){
		func(c *Config) { c.AllowedRepos = []string{filepath.Dir(root)} },
		func(c *Config) { c.AllowedSources = []string{root} },
		func(c *Config) { c.WorkDir = filepath.Join(root, "work") },
		func(c *Config) { c.ProtectedPaths = []string{filepath.Join(root, "tls.key")} },
		func(c *Config) { c.Capture = &protocol.CaptureProfile{Source: root} },
		func(c *Config) { c.Capture = &protocol.CaptureProfile{Repo: root} },
	} {
		c := cfg
		protect(&c)
		if len(c.restoreRoots()) != 0 {
			t.Fatal("advertised protected restore root")
		}
	}
	setRestoreTestAccess(t, root, false)
	if len(cfg.restoreRoots()) != 0 {
		t.Fatal("accepted non-private root")
	}
}

func TestBrowseRestore(t *testing.T) {
	cfg, root := restoreConfig(t)
	cfg.EnableRestore = false // local browsing
	for _, name := range []string{"Alpha", "beta", "private", ".hidden", "beta/.hidden", "future"} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Symlink("Alpha", filepath.Join(root, "link"))
	protected := []string{filepath.Join(root, "private"), filepath.Join(root, "future", "protected")}
	browse := func(dir, term string) protocol.RestoreReply {
		return BrowseRestore(cfg, protected, protocol.RestoreCommand{Root: root, Directory: dir, Query: term})
	}
	if got := browse("", ""); got.Code != "ok" || got.Empty || !slices.Equal(got.Items, []string{"Alpha", "beta", "future"}) {
		t.Fatalf("unexpected items: %+v", got)
	}
	for _, bad := range []string{"link", "private", ".hidden", "beta/..", "beta//child", "/beta", `beta\child`, "beta:stream"} {
		if got := browse(bad, ""); got.Code != "denied" || got.Empty {
			t.Fatalf("unsafe path %q: %+v", bad, got)
		}
	}
	if got := BrowseRestore(cfg, nil, protocol.RestoreCommand{Root: filepath.Join(root, "Alpha")}); got.Code != "denied" {
		t.Fatal("accepted unconfigured root")
	}
	if !browse("Alpha", "").Empty || browse("beta", "missing").Empty || browse("future", "").Empty {
		t.Fatal("incorrect empty signal")
	}
	for i := range 201 {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("test%d", i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if got := browse("", " TEST "); len(got.Items) != 200 || !got.Truncated || !slices.IsSorted(got.Items) {
		t.Fatal("bad search limit")
	}
}

func restoreArchive(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range headers {
		h.Mode = 0777
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(bytes.Repeat([]byte{'a'}, int(h.Size))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const restoreTestID = "xfer_12345678901234567890abcd"

func TestRestoreSession(t *testing.T) {
	cfg, root := restoreConfig(t)
	out := make(chan protocol.Envelope, 16)
	s := captureSession(t, NewClient("", cfg, TLSOptions{}, nil), out)
	defer s.close()
	target := filepath.Join(root, "new", "nested")
	env := protocol.Envelope{V: protocol.ProtocolVersion, NodeID: "node", Generation: 7, Type: protocol.TypeRestoreCommand}
	for _, mutate := range []func(*protocol.Envelope){
		func(e *protocol.Envelope) { e.NodeID = "other" }, func(e *protocol.Envelope) { e.Generation++ },
		func(e *protocol.Envelope) { e.MessageID = "" }, func(e *protocol.Envelope) { e.AttemptID = "attempt" },
	} {
		bad := env
		bad.MessageID = "bad"
		mutate(&bad)
		s.handle(bad)
	}
	exchange := func(cmd protocol.RestoreCommand, code string) {
		t.Helper()
		env.MessageID = "msg_" + cmd.Action
		env.Payload, _ = json.Marshal(cmd)
		s.handle(env)
		select {
		case got := <-out:
			var reply protocol.RestoreReply
			if got.Type != protocol.TypeRestoreReply || got.MessageID != env.MessageID || got.NodeID != "node" || got.Generation != 7 ||
				json.Unmarshal(got.Payload, &reply) != nil || reply.Code != code {
				t.Fatalf("%s: unexpected reply %s: %s", cmd.Action, got.MessageID, got.Payload)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing reply")
		}
	}
	exchange(protocol.RestoreCommand{Action: "browse", Root: root}, "ok")
	exchange(protocol.RestoreCommand{Action: "check", TargetDir: target}, "ok")
	begin := protocol.RestoreCommand{Action: "begin", TransferID: restoreTestID, TargetDir: target}
	exchange(begin, "ok")
	exchange(begin, "busy")
	archive := restoreArchive(t, tar.Header{Name: "d/", Typeflag: tar.TypeDir}, tar.Header{Name: "d/.file", Typeflag: tar.TypeReg, Size: 5})
	for i := 0; i < len(archive); i += 1000 {
		exchange(protocol.RestoreCommand{Action: "data", TransferID: restoreTestID, Offset: int64(i), Chunk: archive[i:min(i+1000, len(archive))]}, "ok")
	}
	if _, err := os.Lstat(filepath.Dir(target)); !os.IsNotExist(err) {
		t.Fatal("created target before verified finish")
	}
	exchange(protocol.RestoreCommand{Action: "finish", TransferID: restoreTestID, Offset: int64(len(archive)), Digest: fmt.Sprintf("%x", sha256.Sum256(archive))}, "ok")
	name := filepath.Join(target, "d", ".file")
	if b, err := os.ReadFile(name); err != nil || string(b) != "aaaaa" {
		t.Fatalf("bad file %q %v", b, err)
	}
	if info, err := os.Stat(name); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Fatal("unsafe permissions")
	}
	exchange(begin, "not_empty")
	if entries, err := os.ReadDir(cfg.StateDir); err != nil || len(entries) != 0 {
		t.Fatal("staging file left over")
	}
}

func TestRestoreRejectArchive(t *testing.T) {
	reg := tar.Header{Name: "ok", Typeflag: tar.TypeReg, Size: 4}
	for _, h := range []tar.Header{
		{Name: "../escape", Typeflag: tar.TypeReg}, {Name: "/absolute", Typeflag: tar.TypeReg},
		{Name: `..\escape`, Typeflag: tar.TypeReg}, {Name: "file:stream", Typeflag: tar.TypeReg},
		{Name: "missing/file", Typeflag: tar.TypeReg}, {Name: "ok/child", Typeflag: tar.TypeDir}, reg,
		{Name: "link", Linkname: "ok", Typeflag: tar.TypeLink}, {Name: "link", Linkname: "ok", Typeflag: tar.TypeSymlink},
		{Name: "fifo", Typeflag: tar.TypeFifo},
	} {
		if walkRestoreTar(t.Context(), bytes.NewReader(restoreArchive(t, reg, h)), nil) {
			t.Fatalf("accepted unsafe header %+v", h)
		}
	}
	archive := restoreArchive(t, reg)
	for _, bad := range [][]byte{archive[:len(archive)-512], append(archive, 0)} {
		if walkRestoreTar(t.Context(), bytes.NewReader(bad), nil) {
			t.Fatal("accepted missing trailer or trailing bytes")
		}
	}
}

func TestRestoreCleanupAndRecheck(t *testing.T) {
	cfg, root := restoreConfig(t)
	var r restoreReceiver
	defer r.reset()
	id := "xfer_" + strings.Repeat("a", 32)
	begin := protocol.RestoreCommand{Action: "begin", TargetDir: root, TransferID: id}
	archive := restoreArchive(t, tar.Header{Name: "ok", Typeflag: tar.TypeReg, Size: 5})
	data := protocol.RestoreCommand{Action: "data", TransferID: id, Chunk: archive}
	finish := protocol.RestoreCommand{Action: "finish", TransferID: id, Offset: int64(len(archive)), Digest: fmt.Sprintf("%x", sha256.Sum256(archive))}
	check := func(cmd protocol.RestoreCommand, want string) {
		t.Helper()
		if code := r.command(t.Context(), cfg, cmd).Code; code != want {
			t.Fatalf("%s: got %q, want %q", cmd.Action, code, want)
		}
	}
	check(protocol.RestoreCommand{Action: "begin", TransferID: "xfer_bad", TargetDir: root}, "denied")
	check(begin, "ok")
	check(protocol.RestoreCommand{Action: "abort", TransferID: id}, "ok")
	check(begin, "ok")
	check(data, "ok")
	check(data, "denied")
	check(begin, "ok")
	check(data, "ok")
	bad := finish
	bad.Digest = strings.Repeat("0", 64)
	check(bad, "failed")
	check(begin, "ok")
	check(data, "ok")
	path := filepath.Join(root, "ok")
	if err := os.WriteFile(path, []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	check(finish, "not_empty")
	if b, err := os.ReadFile(path); err != nil || string(b) != "safe" {
		t.Fatal("overwrote existing file")
	}
	if entries, err := os.ReadDir(cfg.StateDir); err != nil || len(entries) != 0 {
		t.Fatal("staged data retained")
	}
}

func TestRestoreNoClobber(t *testing.T) {
	cfg, root := restoreConfig(t)
	outside := filepath.Join(cfg.StateDir, "outside")
	if err := os.WriteFile(outside, []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"relative", cfg.StateDir, filepath.Join(root, ".hidden"), root + string(filepath.Separator) + ".."} {
		if _, code := restoreTarget(cfg, target, false); code != "denied" {
			t.Fatalf("accepted %q", target)
		}
	}
	// Race a new entry into the destination *after* its final empty check.
	dst, code := restoreTarget(cfg, root, true)
	if code != "ok" {
		t.Fatal(code)
	}
	defer dst.Close()
	victim := filepath.Join(root, "file")
	if err := os.WriteFile(victim, []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	archive := restoreArchive(t, tar.Header{Name: "file", Typeflag: tar.TypeReg, Size: 4})
	if walkRestoreTar(t.Context(), bytes.NewReader(archive), dst) {
		t.Fatal("overwrote file created after preflight")
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "safe" {
		t.Fatal("existing file changed")
	}
	if err := os.Remove(victim); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, victim); err != nil {
		t.Skip("symlinks unavailable")
	}
	if walkRestoreTar(t.Context(), bytes.NewReader(archive), dst) {
		t.Fatal("overwrote link")
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "safe" {
		t.Fatal("link target changed")
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(cfg.StateDir, link); err != nil {
		t.Fatal(err)
	}
	if dir, code := restoreTarget(cfg, filepath.Join(link, "sub"), true); dir != nil || code != "denied" {
		t.Fatal("accepted linked ancestor")
	}
}

func TestRestoreDisconnectAndExpiry(t *testing.T) {
	cfg, root := restoreConfig(t)
	synctest.Test(t, func(t *testing.T) {
		out := make(chan protocol.Envelope, 4)
		s := captureSession(t, NewClient("", cfg, TLSOptions{}, nil), out)
		defer s.close()
		for _, expire := range []bool{true, false} {
			payload, _ := json.Marshal(protocol.RestoreCommand{Action: "begin", TargetDir: root, TransferID: restoreTestID})
			s.handle(protocol.Envelope{V: protocol.ProtocolVersion, Type: protocol.TypeRestoreCommand, MessageID: "begin", NodeID: "node", Generation: 7, Payload: payload})
			if !bytes.Contains((<-out).Payload, []byte(`"ok"`)) {
				t.Fatal("failed to start transfer")
			}
			if expire {
				time.Sleep(restoreIdle + time.Second)
				synctest.Wait()
			} else {
				s.close()
			}
			if entries, err := os.ReadDir(cfg.StateDir); err != nil || len(entries) != 0 {
				t.Fatal("staging not cleaned up")
			}
		}
	})
}
