package bootstrap

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/api"
	"github.com/ACnoway/duobei/internal/auth"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/hooks"
	"github.com/ACnoway/duobei/internal/scheduler"
	"github.com/ACnoway/duobei/internal/store"
	"github.com/ACnoway/duobei/internal/vault"
	"github.com/ACnoway/duobei/internal/version"
	"github.com/ACnoway/duobei/web"
)

type ServerConfig struct {
	ListenAddr      string
	DataDir         string
	KeyFile         string
	AgentStateDir   string
	AllowedSources  []string
	AllowedRepos    []string
	AllowedRestores []string
	WorkDir         string
	EnableDocker    bool
	EnableScripts   bool
	Paused          bool
}

func RunServer(ctx context.Context, cfg ServerConfig) error {
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "127.0.0.1:8090"
	}
	if cfg.DataDir == "" {
		cfg.DataDir = "./var/server"
	}
	if cfg.KeyFile == "" {
		// Master key separated from database volume by default.
		cfg.KeyFile = filepath.Join(filepath.Dir(cfg.DataDir), "keys", "master.key")
	}
	if cfg.AgentStateDir == "" {
		cfg.AgentStateDir = filepath.Join(filepath.Dir(cfg.DataDir), "agent")
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = filepath.Join(cfg.AgentStateDir, "work")
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o750); err != nil {
		return err
	}

	// Recover any unrecovered maintenance watchdog states left by previous crashes.
	hooks.RecoverPendingOnStartup(ctx, cfg.WorkDir)

	dbPath := filepath.Join(cfg.DataDir, "duobei.db")
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	v := vault.New(db, cfg.KeyFile)
	if err := v.LoadAndTryUnlock(ctx); err != nil {
		return fmt.Errorf("load vault: %w", err)
	}

	setupTokenFile := filepath.Join(cfg.DataDir, "setup.token")
	authSvc := auth.NewService(db, setupTokenFile)
	if _, needed, err := authSvc.EnsureSetupToken(ctx); err != nil {
		return fmt.Errorf("prepare setup token: %w", err)
	} else if needed {
		log.Printf("[duobei] first-run setup required; token written to %s", setupTokenFile)
	}

	binPath, _ := os.Executable()
	agentCfg := agent.Config{
		StateDir:        cfg.AgentStateDir,
		AllowedSources:  cfg.AllowedSources,
		AllowedRepos:    cfg.AllowedRepos,
		AllowedRestores: cfg.AllowedRestores,
		WorkDir:         cfg.WorkDir,
		EnableDocker:    cfg.EnableDocker,
		EnableScripts:   cfg.EnableScripts,
		BinaryPath:      binPath,
		ProtectedPaths:  []string{cfg.DataDir, cfg.KeyFile, cfg.KeyFile + ".next", cfg.KeyFile + ".retiring"},
	}

	resticEng := engine.NewResticEngine()
	runner := scheduler.NewRunner(db, v, resticEng, agentCfg)
	webFS, err := web.DistFS()
	if err != nil {
		log.Printf("[duobei] warning: embedded web dist unavailable: %v", err)
	}

	apiSrv := api.NewServer(db, authSvc, v, resticEng, runner, agentCfg, webFS)
	runner.SetCaptureNotifier(func() { apiSrv.Broker().Publish("capture.changed", nil) })
	if cfg.Paused {
		if err := apiSrv.SetPaused(ctx, true, "disaster_recovery_rebuild_mode"); err != nil {
			return fmt.Errorf("persist recovery pause: %w", err)
		}
	}
	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           apiSrv,
		ReadHeaderTimeout: 15 * time.Second,
	}

	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	serverCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	clockDone := make(chan struct{})
	go func() {
		defer close(clockDone)
		runner.RunCaptureClock(serverCtx)
	}()
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-serverCtx.Done()
		log.Printf("[duobei] shutting down server...")
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	vs := v.Status()
	log.Printf("[duobei] server %s listening on %s (vault initialized=%v mode=%s locked=%v)",
		version.Current().Version, cfg.ListenAddr, vs.Initialized, vs.Mode, vs.Locked)
	err = httpSrv.Serve(listener)
	stop()
	<-shutdownDone
	<-clockDone
	if err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// RunAgent prints/verifies local agent device identity & capabilities, optionally enrolls, and connects outbound via WSS.
func RunAgent(ctx context.Context, cfg agent.Config, serverURL, enrollToken string, tlsOpts agent.TLSOptions, probeOnly bool) error {
	if cfg.StateDir == "" {
		cfg.StateDir = "./var/agent"
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = filepath.Join(cfg.StateDir, "work")
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o750); err != nil {
		return err
	}

	hooks.RecoverPendingOnStartup(ctx, cfg.WorkDir)

	if enrollToken != "" && serverURL != "" {
		id, err := agent.Enroll(ctx, serverURL, enrollToken, cfg, tlsOpts)
		if err != nil {
			return fmt.Errorf("agent enroll: %w", err)
		}
		log.Printf("[duobei-agent] enrolled successfully as node %s", id.DeviceID)
	}

	id, err := agent.LoadOrCreateIdentity(cfg.StateDir)
	if err != nil {
		return fmt.Errorf("load agent identity: %w", err)
	}
	caps := agent.ProbeCapabilities(ctx, cfg)
	out, _ := json.MarshalIndent(map[string]any{
		"version":      version.Current(),
		"deviceId":     id.DeviceID,
		"publicKey":    id.PubB64,
		"capabilities": caps,
	}, "", "  ")
	fmt.Println(string(out))

	if probeOnly {
		return nil
	}

	runCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	if serverURL != "" {
		log.Printf("[duobei-agent] connecting outbound WSS to %s (deviceId=%s)", serverURL, id.DeviceID)
		client := agent.NewClient(serverURL, cfg, tlsOpts, nil)
		return client.Run(runCtx)
	}

	log.Printf("[duobei-agent] local standby ready (stateDir=%s); waiting for signal", cfg.StateDir)
	<-runCtx.Done()
	return nil
}

func SplitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
