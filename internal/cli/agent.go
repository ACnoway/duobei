// Package cli shares agent startup between the unified and standalone commands.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/engine"
	"github.com/ACnoway/duobei/internal/hooks"
	"github.com/ACnoway/duobei/internal/protocol"
	"github.com/ACnoway/duobei/internal/version"
)

func validServerURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/agent/v1/connect") {
		return false
	}
	return u.Scheme == "https" || (u.Scheme == "http" && (u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()))
}

func RunAgent(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	stateDir := fs.String("state-dir", EnvOr("DUOBEI_AGENT_DIR", "./var/agent"), "Agent state directory")
	workDir := fs.String("work-dir", EnvOr("DUOBEI_WORK_DIR", ""), "Agent work/cache directory")
	sources := fs.String("allowed-sources", EnvOr("DUOBEI_ALLOWED_SOURCES", "/srv,/var/www,/data"), "Comma-separated allowed source roots")
	repos := fs.String("allowed-repos", EnvOr("DUOBEI_ALLOWED_REPOS", "/var/lib/duobei/repos,/srv/backups"), "Comma-separated allowed repository roots")
	restores := fs.String("allowed-restores", EnvOr("DUOBEI_ALLOWED_RESTORES", "/var/lib/duobei/restores"), "Comma-separated allowed restore roots")
	var profile protocol.CaptureProfile
	fs.StringVar(&profile.Source, "capture-source", "", "Opt in to backup of this absolute local directory (requires --capture-repo and --capture-native-id)")
	fs.StringVar(&profile.Repo, "capture-repo", "", "Absolute existing local Restic repository; put its password in a private <state-dir>/capture.password file")
	fs.StringVar(&profile.NativeID, "capture-native-id", "", "Pinned Restic repository ID (64 lowercase hexadecimal characters)")
	enableRestore := fs.Bool("enable-restore", EnvBool("DUOBEI_ENABLE_RESTORE"), "Receive restores into empty targets under existing private --allowed-restores directories")
	enableDocker := fs.Bool("enable-docker", EnvBool("DUOBEI_ENABLE_DOCKER"), "Enable Docker maintenance capability")
	enableScripts := fs.Bool("enable-scripts", EnvBool("DUOBEI_ENABLE_SCRIPTS"), "Enable custom scripts capability")
	serverURL := fs.String("server", EnvOr("DUOBEI_SERVER_URL", ""), "Control plane URL for outbound WSS connection (e.g. https://panel.example.com)")
	enrollToken := fs.String("enroll-token", "", "One-time enrollment token for initial registration")
	tlsCA := fs.String("tls-ca", EnvOr("DUOBEI_TLS_CA", ""), "Custom CA certificate PEM path")
	tlsCert := fs.String("tls-cert", EnvOr("DUOBEI_TLS_CERT", ""), "Client mTLS certificate PEM path")
	tlsKey := fs.String("tls-key", EnvOr("DUOBEI_TLS_KEY", ""), "Client mTLS private key PEM path")
	probe := fs.Bool("probe", false, "Print identity, version, and capabilities JSON then exit")
	stdin := fs.Bool("enroll-stdin", false, "Read the one-time code from standard input")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected agent arguments")
	}
	var capture *protocol.CaptureProfile
	fs.Visit(func(f *flag.Flag) {
		if strings.HasPrefix(f.Name, "capture-") {
			capture = &profile
		}
	})
	if capture != nil && (profile.Source == "" || profile.Repo == "" || profile.NativeID == "") {
		return errors.New("--capture-source, --capture-repo and --capture-native-id must be set together")
	}
	if *enrollToken == "" {
		*enrollToken = os.Getenv("DUOBEI_ENROLL_TOKEN")
	}
	if *stdin {
		if *enrollToken != "" {
			return errors.New("use only one enrollment token source")
		}
		line, err := bufio.NewReader(io.LimitReader(os.Stdin, 4097)).ReadString('\n')
		if (err != nil && err != io.EOF) || len(line) > 4096 || strings.TrimSpace(line) == "" {
			return errors.New("missing or invalid enrollment code")
		}
		*enrollToken = strings.TrimSpace(line)
	}
	if *serverURL == "" && (!*probe || *enrollToken != "") {
		return errors.New("set DUOBEI_SERVER_URL or --server")
	}
	if *serverURL != "" && !validServerURL(*serverURL) {
		return errors.New("use the HTTPS panel base URL (HTTP only on loopback), without credentials, query or fragment")
	}

	binPath, _ := os.Executable()
	cfg := agent.Config{
		StateDir:        *stateDir,
		WorkDir:         *workDir,
		AllowedSources:  SplitCSV(*sources),
		AllowedRepos:    SplitCSV(*repos),
		AllowedRestores: SplitCSV(*restores),
		EnableRestore:   *enableRestore,
		EnableDocker:    *enableDocker,
		EnableScripts:   *enableScripts,
		BinaryPath:      binPath,
		Capture:         capture,
	}
	return runAgentService(ctx, func(ctx context.Context) error {
		return run(ctx, cfg, *serverURL, *enrollToken, agent.TLSOptions{CAFile: *tlsCA, CertFile: *tlsCert, KeyFile: *tlsKey}, *probe)
	})
}

func run(ctx context.Context, cfg agent.Config, serverURL, enrollToken string, tlsOpts agent.TLSOptions, probeOnly bool) error {
	if cfg.StateDir == "" {
		cfg.StateDir = "./var/agent"
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = filepath.Join(cfg.StateDir, "work")
	}
	cfg.ProtectedPaths = append(cfg.ProtectedPaths, tlsOpts.KeyFile, tlsOpts.CertFile, tlsOpts.CAFile)
	executor, err := engine.NewAgentCapture(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o750); err != nil {
		return err
	}

	hooks.RecoverPendingOnStartup(ctx, cfg.WorkDir)

	id, err := agent.LoadOrCreateIdentity(cfg.StateDir)
	if err != nil {
		return err
	}
	if id.DeviceID != "" && enrollToken != "" {
		return errors.New("identity already enrolled; remove the enrollment token and restart")
	}
	if enrollToken != "" {
		id, err = agent.Enroll(ctx, serverURL, enrollToken, cfg, tlsOpts)
		if err != nil {
			return fmt.Errorf("agent enroll: %w", err)
		}
		log.Printf("[duobei-agent] enrolled successfully as node %s", id.DeviceID)
	}

	if id.DeviceID == "" && !probeOnly {
		return errors.New("not enrolled; register with --enroll-stdin --probe first")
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

	log.Printf("[duobei-agent] connecting outbound WSS to %s (deviceId=%s)", serverURL, id.DeviceID)
	return agent.NewClient(serverURL, cfg, tlsOpts, executor).Run(runCtx)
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

func EnvOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func EnvBool(key string) bool {
	v := os.Getenv(key)
	return v == "1" || v == "true" || v == "TRUE"
}
