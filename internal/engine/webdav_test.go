package engine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWebDAVCloudValidation(t *testing.T) {
	var cfg CloudConfig
	if err := json.Unmarshal([]byte(`{"name":"home","provider":"webdav","endpoint":"https://DAV.example:443/remote.php/dav/files/a@b","folder":"备份/a b","user":"alice","secret":"key"}`), &cfg); err != nil || !cfg.valid() {
		t.Fatalf("invalid WebDAV config: %v", err)
	}
	if cfg.Root() != "home:备份/a b" || cfg.davEndpoint().String() != "https://dav.example/remote.php/dav/files/a@b/" {
		t.Fatal("wrong base or root")
	}
	for _, endpoint := range []string{"https://example.com", "https://[2001:db8::1]:8443/dav/", "https://example.com:1234/备份/a%20b"} {
		c := cfg
		c.Endpoint = endpoint
		if !c.valid() {
			t.Errorf("rejected %q", endpoint)
		}
	}
	for _, endpoint := range []string{
		"", "http://example.com", "ftp://example.com", "//host", "https:host", "https:///dav", "https://user:pass@host", "https://@host",
		"https://host?", "https://host/#", "https://host/#frag", "https://host/dav?q=1", "https://host:0", "https://host:65536", "https://host:",
		"https://[fe80::1%25eth0]", "https://bad..host", "https://host:/dav", "https://host//", "https://host/a//b", "https://host/./a",
		"https://host/../a", "https://host/a/%2E%2e/", "https://host/%252e%252e/", "https://host/%2f", "https://host/%5c", "https://host/\\a",
		"https://host/%00", "https://host/%0a", "https://host/\r", "https://host/%zz", "https://host/" + strings.Repeat("a", 2048),
	} {
		c := cfg
		c.Endpoint = endpoint
		if c.valid() {
			t.Errorf("accepted endpoint %q", endpoint)
		}
	}
	for _, folder := range []string{"", "/", "../vault", "a/../b", "a//b", "a/", "a:remote"} {
		c := cfg
		c.Folder = folder
		if c.valid() {
			t.Errorf("accepted folder %q", folder)
		}
	}
	cfg.Region = "us-east-1"
	if cfg.valid() {
		t.Fatal("accepted region for WebDAV")
	}
	cfg.Provider, cfg.Folder = "aws", "bucket"
	if cfg.valid() {
		t.Fatal("accepted custom endpoint for AWS")
	}
}

func TestDAVBridge(t *testing.T) {
	const allow = "DUOBEI_OUTBOUND_ALLOW_CIDRS"
	t.Setenv(allow, "")
	var requests atomic.Int32
	const listing = `<d:multistatus xmlns:d="DAV:"><d:response><d:href>/dav/home/site/</d:href></d:response></d:multistatus>`
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get(davCapability) != "" || r.Referer() != "" || r.Header.Get("Authorization") != "Basic abc" {
			t.Error("wrong headers forwarded")
		}
		switch r.URL.Path {
		case "/dav/home/":
			if r.Method != "PROPFIND" || r.Header.Get("Depth") != "1" {
				t.Error("wrong PROPFIND")
			}
			w.WriteHeader(207)
			io.WriteString(w, listing)
		case "/dav/home/file":
			if r.Method != "MOVE" || r.Header.Get("Destination") != "https://"+r.Host+"/dav/home/new" {
				t.Error("wrong MOVE destination")
			}
			w.WriteHeader(201)
		case "/dav/home/redirect":
			w.Header().Set("Location", "https://127.0.0.1/private")
			w.WriteHeader(307)
		default:
			t.Errorf("unexpected upstream URL: %s", r.URL)
		}
	}))
	defer upstream.Close()
	base := parseDAVEndpoint(upstream.URL + "/dav/")
	b := newDAVBridge(base, "home", "127.0.0.1:1234")
	defer b.transport.CloseIdleConnections()
	b.transport.TLSClientConfig = upstream.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	call := func(method, path, cap, dst string, status int) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, path, nil)
		req.Host = b.local
		req.Header.Set(davCapability, cap)
		req.Header.Set("Depth", "1")
		req.Header.Set("Referer", "http://"+b.local+"/dav/")
		req.Header.Set("Authorization", "Basic abc")
		req.Header.Set("Destination", dst)
		w := httptest.NewRecorder()
		b.ServeHTTP(w, req)
		if w.Code != status || w.Header().Get("Location") != "" || (status == 207 && w.Body.String() != listing) {
			t.Fatalf("%s %s: got %d %q, want %d", method, path, w.Code, w.Body, status)
		}
	}
	// Policy is enforced by each new dial, even after a successful listing.
	call("PROPFIND", "/dav/home/", b.token, "", 502)
	t.Setenv(allow, "127.0.0.1/32")
	call("PROPFIND", "/dav/home/", b.token, "", 207)
	call("MOVE", "/dav/home/file", b.token, "http://"+b.local+"/dav/home/new", 201)
	call("MOVE", "/dav/home/file", b.token, "http://other/dav/home/new", 403)
	call("GET", "/dav/home/redirect", b.token, "", 403)
	call("GET", "/dav/home/file", "wrong", "", 403)
	for _, path := range []string{"/dav/home2/", "/dav/home/../secret", "/dav/home/%2fsecret", "https://other/dav/home/"} {
		call("GET", path, b.token, "", 403)
	}
	b.transport.CloseIdleConnections()
	t.Setenv(allow, "")
	call("PROPFIND", "/dav/home/", b.token, "", 502)
	if n := requests.Load(); n != 3 {
		t.Fatalf("unexpected upstream request count: %d", n)
	}
}

func TestDAVBridgeLifetime(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	local, token, err := startDAVBridge(ctx, parseDAVEndpoint("https://example.com/a%20b"), "home")
	if err != nil || !strings.HasPrefix(local, "http://127.0.0.1:") || !strings.HasSuffix(local, "/a%20b/") || len(token) < 20 {
		t.Fatalf("unexpected bridge %s: %v", local, err)
	}
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Get(local + "home")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatal("accepted missing capability")
	}
	cancel()
	until := time.Now().Add(2 * time.Second)
	for time.Now().Before(until) {
		resp, err := client.Get(local + "home")
		if err != nil {
			return
		}
		resp.Body.Close()
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("bridge still running after command cancellation")
}
