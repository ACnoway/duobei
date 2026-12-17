package gateway_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/gateway"
	"github.com/ACnoway/duobei/internal/store"
)

// TestControlPlaneSimulatedAgentScale benchmarks 5, 50, and 100 simulated concurrent agents (P3 3.11 / V13).
func TestControlPlaneSimulatedAgentScale(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(root, "scale.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	_, _ = db.SQL.ExecContext(ctx, `INSERT INTO users(id,login,password_hash) VALUES('u1','admin','h')`)

	gw := gateway.New(db, "scale-server")
	mux := http.NewServeMux()
	mux.HandleFunc("POST /agent/v1/enroll", gw.HandleEnroll)
	mux.HandleFunc("GET /agent/v1/connect", gw.HandleConnect)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	for _, count := range []int{5, 50, 100} {
		t.Run(fmt.Sprintf("%d_agents", count), func(t *testing.T) {
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()

			latencies := make([]time.Duration, count)
			nodeIDs := make([]string, count)
			var wg sync.WaitGroup

			for i := 0; i < count; i++ {
				enr, err := gw.CreateEnrollment(ctx, "u1", fmt.Sprintf("sim-%d-%d", count, i), nil, 5*time.Minute, "scale")
				if err != nil {
					t.Fatalf("CreateEnrollment: %v", err)
				}
				cfg := agent.Config{StateDir: filepath.Join(root, fmt.Sprintf("a-%d-%d", count, i)), WorkDir: filepath.Join(root, "w")}
				start := time.Now()
				id, err := agent.Enroll(ctx, ts.URL, enr.Token, cfg, agent.TLSOptions{})
				if err != nil {
					t.Fatalf("Enroll agent %d: %v", i, err)
				}
				latencies[i] = time.Since(start)
				nodeIDs[i] = id.DeviceID

				wg.Add(1)
				go func(c agent.Config) {
					defer wg.Done()
					client := agent.NewClient(ts.URL, c, agent.TLSOptions{}, nil)
					_ = client.Run(runCtx)
				}(cfg)
			}

			deadline := time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				online := 0
				for _, nid := range nodeIDs {
					if gw.IsOnline(nid) {
						online++
					}
				}
				if online == count {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}

			online := 0
			for _, nid := range nodeIDs {
				if gw.IsOnline(nid) {
					online++
				}
			}
			if online != count {
				t.Fatalf("expected %d agents online, got %d", count, online)
			}

			sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
			p50 := latencies[len(latencies)/2]
			p95 := latencies[(len(latencies)*95)/100]
			t.Logf("scale=%d agents: all online, enroll P50=%s P95=%s", count, p50, p95)

			cancel()
			wg.Wait()
		})
	}
}
