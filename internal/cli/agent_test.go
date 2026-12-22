package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ACnoway/duobei/internal/agent"
)

func TestAgentEnrollment(t *testing.T) {
	for _, raw := range []string{"http://example.org", "https://user@example.org", "https://example.org/?a=1", "https://example.org/agent/v1/connect"} {
		if validServerURL(raw) {
			t.Fatalf("accepted %q", raw)
		}
	}
	if !validServerURL("https://example.org") || !validServerURL("http://[::1]:8090") {
		t.Fatal("valid base rejected")
	}
	var requests atomic.Int32
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/v1/enroll" {
			t.Error("unexpected redirect")
			w.WriteHeader(404)
			return
		}
		if requests.Add(1) == 1 {
			http.Redirect(w, r, "/wrong", 307)
			return
		}
		w.Write([]byte(`{"nodeId":"test-node"}`))
	}))
	defer panel.Close()
	dir := t.TempDir()
	args := []string{"--server", panel.URL, "--state-dir", dir, "--probe", "--enroll-token", "test-only"}
	t.Setenv("DUOBEI_ENROLL_TOKEN", "")
	if RunAgent(context.Background(), args) == nil {
		t.Fatal("accepted redirect")
	}
	if err := RunAgent(context.Background(), args); err != nil {
		t.Fatal(err)
	}
	if RunAgent(context.Background(), args) == nil || requests.Load() != 2 {
		t.Fatal("re-enrollment should not replace identity")
	}
	id, err := agent.LoadOrCreateIdentity(dir)
	if err != nil || id.DeviceID != "test-node" {
		t.Fatal("enrollment did not persist")
	}
}
