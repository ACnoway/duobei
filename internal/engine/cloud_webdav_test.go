package engine

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
)

// Re-executed as both Rclone and Restic. No installed tool or Internet needed.
func fakeDAVCommand() {
	args := os.Args[1:]
	if os.Getenv("RCLONE_CONFIG") != os.DevNull || os.Getenv("RCLONE_WEBDAV_URL") != "" || strings.Contains(strings.Join(args, " "), "private") {
		os.Exit(2)
	}
	if slices.Equal(args, []string{"obscure", "-"}) {
		password, _ := io.ReadAll(os.Stdin)
		switch string(password) {
		case "private-first\n":
			fmt.Println("obscured-one")
		case "private-next\n":
			fmt.Println("obscured-two")
		case "private-reject\n":
			fmt.Println("obscured-reject")
		default:
			os.Exit(3)
		}
		return
	}
	get := func(key string) string { return os.Getenv("RCLONE_CONFIG_HOME_" + key) }
	base := get("URL")
	key, token, _ := strings.Cut(get("HEADERS"), ",")
	if get("TYPE") != "webdav" || get("VENDOR") != "other" || get("USER") != "private-user" ||
		!strings.HasPrefix(base, "http://127.0.0.1:") || !strings.HasSuffix(base, "/dav/") ||
		key != davCapability || len(token) < 20 || os.Getenv("HTTPS_PROXY") != "" ||
		(get("PASS") != "obscured-one" && get("PASS") != "obscured-two") {
		os.Exit(4)
	}
	// The bridge must be live, but not forward requests outside the folder.
	req, _ := http.NewRequest("GET", base+"other", nil)
	req.Header.Set(key, token)
	resp, err := (&http.Client{Timeout: time.Second}).Do(req)
	if err != nil || resp.StatusCode != 403 {
		os.Exit(5)
	}
	resp.Body.Close()
	switch args[0] {
	case "lsf":
		if !slices.Equal(args, []string{"lsf", "--max-depth", "1", "--retries", "1", "--", "home:root"}) &&
			!slices.Equal(args, []string{"lsf", "--max-depth", "1", "--", "home:root"}) &&
			!slices.Equal(args, []string{"lsf", "--max-depth", "1", "--", "home:root/site"}) {
			os.Exit(6)
		}
	case "lsjson":
		fmt.Println(`[{"Path":"site","IsDir":true}]`)
	case "about":
		fmt.Println(`{"free":42}`)
	case "-o":
		if !strings.HasPrefix(args[1], "rclone.program=") || !slices.Contains(args, "cat") || os.Getenv("RESTIC_REPOSITORY") != "rclone:home:root/site" {
			os.Exit(7)
		}
		fmt.Println(`{"id":"repo"}`)
	default:
		os.Exit(8)
	}
}

func TestManagedWebDAV(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	v := vault.New(db, filepath.Join(dir, "master.key"))
	if err := v.InitAuto(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`INSERT INTO users(id,login,password_hash) VALUES ('a','alice','-')`); err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, rcloneExe("rclone")), data, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("DUOBEI_TEST_DAV", "1")
	t.Setenv("RCLONE_CONFIG_HOME_HEADERS", "bad")
	t.Setenv("RCLONE_WEBDAV_URL", "https://bad.example/")
	t.Setenv("HTTPS_PROXY", "http://bad.example/")
	r := &ResticEngine{Binary: bin, Rclone: &RcloneInstaller{}}
	if err := r.LoadCloud(ctx, db, v); err != nil {
		t.Fatal(err)
	}
	cfg := CloudConfig{Name: "home", Folder: "root", Provider: "jianguoyun", User: "private-user", Secret: "private-first"}
	if err := r.SaveCloud(ctx, "a", cfg, false); err != nil {
		t.Fatal(err)
	}
	cfg.Provider, cfg.Endpoint, cfg.Secret = "webdav", "https://DAV.jianguoyun.com:443/dav", "private-next"
	for _, endpoint := range []string{"https://other.example/dav/", "https://dav.jianguoyun.com/other/", "https://dav.jianguoyun.com:8443/dav/"} {
		bad := cfg
		bad.Endpoint = endpoint
		if err := r.SaveCloud(ctx, "a", bad, true); err != ErrCloudInvalid {
			t.Errorf("endpoint change: %v", err)
		}
	}
	bad := cfg
	bad.User = "mallory"
	if err := r.SaveCloud(ctx, "a", bad, true); err != ErrCloudInvalid {
		t.Errorf("identity change: %v", err)
	}
	if err := r.SaveCloud(ctx, "a", cfg, true); err != nil {
		t.Fatal(err)
	}
	bad = cfg
	bad.Secret = "private-reject"
	if err := r.SaveCloud(ctx, "a", bad, true); err != ErrCloudProbe {
		t.Errorf("failed rotation: %v", err)
	}
	if err := r.LoadCloud(ctx, db, v); err != nil {
		t.Fatal(err)
	}
	ref, _ := r.cloudRef(cfg.Root())
	stored, err := r.readCloud(ctx, cfg.Root(), ref)
	if err != nil || stored.Secret != "obscured-two" || stored.Endpoint != cfg.Endpoint || stored.Provider != "webdav" {
		t.Fatalf("credential not retained in vault: %v", err)
	}
	var child string
	free, _, err := r.BrowseRcloneRoot(ctx, cfg.Root(), func(name string) { child = name })
	if err != nil || free == nil || *free != 42 || child != "site" {
		t.Fatalf("browse or quota: %v", err)
	}
	const repo = "rclone:home:root/site"
	if err := r.checkRemoteEmpty(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ProbeReadOnly(ctx, repo, "password", dir); err != nil {
		t.Fatal(err)
	}
}
