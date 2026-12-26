package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/ACnoway/duobei/internal/bootstrap"
	"github.com/ACnoway/duobei/internal/cli"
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
		listen := fs.String("listen", cli.EnvOr("DUOBEI_LISTEN", "127.0.0.1:8090"), "HTTP listen address")
		dataDir := fs.String("data-dir", cli.EnvOr("DUOBEI_DATA_DIR", "./var/server"), "SQLite and server state directory")
		keyFile := fs.String("key-file", cli.EnvOr("DUOBEI_KEY_FILE", ""), "Master key file path (separate from DB volume)")
		agentDir := fs.String("agent-dir", cli.EnvOr("DUOBEI_AGENT_DIR", ""), "Local agent state directory")
		workDir := fs.String("work-dir", cli.EnvOr("DUOBEI_WORK_DIR", ""), "Working/cache/staging directory")
		sources := fs.String("allowed-sources", cli.EnvOr("DUOBEI_ALLOWED_SOURCES", "/srv,/var/www,/data"), "Comma-separated allowed source roots")
		repos := fs.String("allowed-repos", cli.EnvOr("DUOBEI_ALLOWED_REPOS", "/var/lib/duobei/repos,/srv/backups"), "Comma-separated allowed repository roots")
		cloud := fs.String("rclone-roots", cli.EnvOr("DUOBEI_RCLONE_ROOTS", ""), "Comma-separated Rclone roots (remote:folder) for cloud repositories")
		restores := fs.String("allowed-restores", cli.EnvOr("DUOBEI_ALLOWED_RESTORES", "/var/lib/duobei/restores"), "Comma-separated allowed restore target roots")
		enableDocker := fs.Bool("enable-docker", cli.EnvBool("DUOBEI_ENABLE_DOCKER"), "Allow Docker container stop/start in maintenance window")
		enableScripts := fs.Bool("enable-scripts", cli.EnvBool("DUOBEI_ENABLE_SCRIPTS"), "Explicitly enable custom scripts on local node (default off)")
		paused := fs.Bool("paused", cli.EnvBool("DUOBEI_PAUSED"), "Start in disaster-recovery paused mode (blocks new scheduled dispatches until resumed)")
		_ = fs.Parse(os.Args[2:])

		err := bootstrap.RunServer(ctx, bootstrap.ServerConfig{
			ListenAddr:      *listen,
			DataDir:         *dataDir,
			KeyFile:         *keyFile,
			AgentStateDir:   *agentDir,
			WorkDir:         *workDir,
			AllowedSources:  cli.SplitCSV(*sources),
			AllowedRepos:    cli.SplitCSV(*repos),
			RcloneRoots:     cli.SplitCSV(*cloud),
			AllowedRestores: cli.SplitCSV(*restores),
			EnableDocker:    *enableDocker,
			EnableScripts:   *enableScripts,
			Paused:          *paused,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "server error: %v\n", err)
			os.Exit(1)
		}

	case "allow":
		if err := runAllow(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

	case "agent":
		err := cli.RunAgent(ctx, os.Args[2:])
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
  duobei allow    [flags]   Grant or revoke local capture/repository roots without restarting
  duobei agent    [flags]   Start or probe local agent node
  duobei kit decrypt [flags] Decrypt an offline Recovery Kit to a private tar.gz
  duobei watchdog --state   Internal detached maintenance recovery watchdog
  duobei version            Show build & runtime version info`)
}
