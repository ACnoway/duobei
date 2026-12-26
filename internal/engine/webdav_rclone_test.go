package engine

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Exercise the actual Rclone WebDAV backend (including its header format,
// Basic auth and href parsing), without contacting an external provider.
func TestRcloneWebDAVListing(t *testing.T) {
	bin, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone not installed")
	}
	t.Setenv("DUOBEI_OUTBOUND_ALLOW_CIDRS", "127.0.0.1/32")
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		user, pass, ok := req.BasicAuth()
		if !ok || user != "alice" || pass != "test-only" || req.Header.Get(davCapability) != "" {
			t.Error("invalid authentication or forwarded capability")
			w.WriteHeader(401)
			return
		}
		if req.Method != "PROPFIND" || strings.TrimSuffix(req.URL.Path, "/") != "/dav/backup" {
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(207)
		io.WriteString(w, `<d:multistatus xmlns:d="DAV:"><d:response><d:href>/dav/backup/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response><d:response><d:href>/dav/backup/site/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
	}))
	defer upstream.Close()
	local := httptest.NewUnstartedServer(nil)
	bridge := newDAVBridge(parseDAVEndpoint(upstream.URL+"/dav/"), "backup", local.Listener.Addr().String())
	bridge.transport.TLSClientConfig = upstream.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	defer bridge.transport.CloseIdleConnections()
	local.Config.Handler = bridge
	local.Start()
	defer local.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	obscure := exec.CommandContext(ctx, bin, "obscure", "-")
	obscure.Env = isolatedRcloneEnv(os.Environ())
	obscure.Stdin = strings.NewReader("test-only\n")
	pass, err := obscure.Output()
	if err != nil {
		t.Fatal(err)
	}
	list := exec.CommandContext(ctx, bin, "lsf", "--max-depth", "1", "--retries", "1", "--", "home:backup")
	list.Env = append(isolatedRcloneEnv(os.Environ()), "RCLONE_CONFIG_HOME_TYPE=webdav", "RCLONE_CONFIG_HOME_VENDOR=other",
		"RCLONE_CONFIG_HOME_URL="+local.URL+"/dav/", "RCLONE_CONFIG_HOME_HEADERS="+davCapability+","+bridge.token,
		"RCLONE_CONFIG_HOME_USER=alice", "RCLONE_CONFIG_HOME_PASS="+strings.TrimSpace(string(pass)))
	if output, err := list.Output(); err != nil || strings.TrimSpace(string(output)) != "site/" {
		t.Fatalf("Rclone WebDAV listing failed: %v, %q", err, output)
	}
}
