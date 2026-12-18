package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/bootstrap"
	"github.com/ACnoway/duobei/internal/hooks"
	"github.com/ACnoway/duobei/internal/version"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	ctx := context.Background()
	switch os.Args[1] {
	case "server":
		fs := flag.NewFlagSet("server", flag.ExitOnError)
		listen := fs.String("listen", envOr("DUOBEI_LISTEN", "127.0.0.1:8090"), "HTTP listen address")
		dataDir := fs.String("data-dir", envOr("DUOBEI_DATA_DIR", "./var/server"), "SQLite and server state directory")
		keyFile := fs.String("key-file", envOr("DUOBEI_KEY_FILE", ""), "Master key file path (separate from DB volume)")
		agentDir := fs.String("agent-dir", envOr("DUOBEI_AGENT_DIR", ""), "Local agent state directory")
		workDir := fs.String("work-dir", envOr("DUOBEI_WORK_DIR", ""), "Working/cache/staging directory")
		sources := fs.String("allowed-sources", envOr("DUOBEI_ALLOWED_SOURCES", "/srv,/var/www,/data"), "Comma-separated allowed source roots")
		repos := fs.String("allowed-repos", envOr("DUOBEI_ALLOWED_REPOS", "/var/lib/duobei/repos,/srv/backups"), "Comma-separated allowed repository roots")
		restores := fs.String("allowed-restores", envOr("DUOBEI_ALLOWED_RESTORES", "/var/lib/duobei/restores"), "Comma-separated allowed restore target roots")
		enableDocker := fs.Bool("enable-docker", envBool("DUOBEI_ENABLE_DOCKER"), "Allow Docker container stop/start in maintenance window")
		enableScripts := fs.Bool("enable-scripts", envBool("DUOBEI_ENABLE_SCRIPTS"), "Explicitly enable custom scripts on local node (default off)")
		paused := fs.Bool("paused", envBool("DUOBEI_PAUSED"), "Start in disaster-recovery paused mode (blocks new scheduled dispatches until resumed)")
		_ = fs.Parse(os.Args[2:])

		err := bootstrap.RunServer(ctx, bootstrap.ServerConfig{
			ListenAddr:      *listen,
			DataDir:         *dataDir,
			KeyFile:         *keyFile,
			AgentStateDir:   *agentDir,
			WorkDir:         *workDir,
			AllowedSources:  bootstrap.SplitCSV(*sources),
			AllowedRepos:    bootstrap.SplitCSV(*repos),
			AllowedRestores: bootstrap.SplitCSV(*restores),
			EnableDocker:    *enableDocker,
			EnableScripts:   *enableScripts,
			Paused:          *paused,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "server error: %v\n", err)
			os.Exit(1)
		}

	case "agent":
		fs := flag.NewFlagSet("agent", flag.ExitOnError)
		stateDir := fs.String("state-dir", envOr("DUOBEI_AGENT_DIR", "./var/agent"), "Agent state directory")
		workDir := fs.String("work-dir", envOr("DUOBEI_WORK_DIR", ""), "Agent work/cache directory")
		sources := fs.String("allowed-sources", envOr("DUOBEI_ALLOWED_SOURCES", "/srv,/var/www,/data"), "Comma-separated allowed source roots")
		repos := fs.String("allowed-repos", envOr("DUOBEI_ALLOWED_REPOS", "/var/lib/duobei/repos,/srv/backups"), "Comma-separated allowed repository roots")
		restores := fs.String("allowed-restores", envOr("DUOBEI_ALLOWED_RESTORES", "/var/lib/duobei/restores"), "Comma-separated allowed restore roots")
		enableDocker := fs.Bool("enable-docker", envBool("DUOBEI_ENABLE_DOCKER"), "Enable Docker maintenance capability")
		enableScripts := fs.Bool("enable-scripts", envBool("DUOBEI_ENABLE_SCRIPTS"), "Enable custom scripts capability")
		serverURL := fs.String("server", envOr("DUOBEI_SERVER_URL", ""), "Control plane URL for outbound WSS connection (e.g. https://panel.example.com)")
		enrollToken := fs.String("enroll-token", envOr("DUOBEI_ENROLL_TOKEN", ""), "One-time enrollment token for initial registration")
		tlsCA := fs.String("tls-ca", envOr("DUOBEI_TLS_CA", ""), "Custom CA certificate PEM path")
		tlsCert := fs.String("tls-cert", envOr("DUOBEI_TLS_CERT", ""), "Client mTLS certificate PEM path")
		tlsKey := fs.String("tls-key", envOr("DUOBEI_TLS_KEY", ""), "Client mTLS private key PEM path")
		probe := fs.Bool("probe", false, "Print identity, version, and capabilities JSON then exit")
		_ = fs.Parse(os.Args[2:])

		binPath, _ := os.Executable()
		cfg := agent.Config{
			StateDir:        *stateDir,
			WorkDir:         *workDir,
			AllowedSources:  bootstrap.SplitCSV(*sources),
			AllowedRepos:    bootstrap.SplitCSV(*repos),
			AllowedRestores: bootstrap.SplitCSV(*restores),
			EnableDocker:    *enableDocker,
			EnableScripts:   *enableScripts,
			BinaryPath:      binPath,
		}
		err := runAgentService(ctx, func(ctx context.Context) error {
			return bootstrap.RunAgent(ctx, cfg, *serverURL, *enrollToken, agent.TLSOptions{CAFile: *tlsCA, CertFile: *tlsCert, KeyFile: *tlsKey}, *probe)
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "agent error: %v\n", err)
			os.Exit(1)
		}

	case "kit":
		os.Exit(runKit(os.Args[2:], os.Stdin, os.Stderr))

	case "watchdog":
		fs := flag.NewFlagSet("watchdog", flag.ExitOnError)
		statePath := fs.String("state", "", "Path to recovery state JSON file")
		_ = fs.Parse(os.Args[2:])
		if *statePath == "" {
			fmt.Fprintln(os.Stderr, "watchdog requires --state <path>")
			os.Exit(2)
		}
		if err := hooks.RunWatchdogLoop(ctx, *statePath); err != nil {
			fmt.Fprintf(os.Stderr, "watchdog error: %v\n", err)
			os.Exit(1)
		}

	case "version":
		b, _ := json.MarshalIndent(version.Current(), "", "  ")
		fmt.Println(string(b))

	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `duobei - 多备一份 · 多节点备份面板

Usage:
  duobei server   [flags]   Start control plane & embedded web console
  duobei agent    [flags]   Start or probe local agent node
  duobei kit decrypt [flags] Decrypt an offline Recovery Kit to a private tar.gz
  duobei watchdog --state   Internal detached maintenance recovery watchdog
  duobei version            Show build & runtime version info`)
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envBool(key string) bool {
	v := os.Getenv(key)
	return v == "1" || v == "true" || v == "TRUE"
}
