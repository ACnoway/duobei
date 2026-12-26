package main

import (
	"flag"
	"fmt"
	"path/filepath"

	"github.com/ACnoway/duobei/internal/agent"
	"github.com/ACnoway/duobei/internal/cli"
)

func runAllow(args []string) error {
	fs := flag.NewFlagSet("allow", flag.ContinueOnError)
	data := cli.EnvOr("DUOBEI_DATA_DIR", "./var/server")
	state := fs.String("agent-dir", cli.EnvOr("DUOBEI_AGENT_DIR", filepath.Join(filepath.Dir(data), "agent")), "Server's embedded agent directory")
	source := fs.String("source", "", "Existing directory for capture (absolute path)")
	repo := fs.String("repo", "", "Existing directory for repositories (absolute path)")
	revoke := fs.Bool("revoke", false, "Remove the matching supplementary grant; does not change server flags")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || (*source == "" && *repo == "") {
		return fmt.Errorf("duobei allow [--agent-dir DIR] [--revoke] --source PATH and/or --repo PATH")
	}
	for _, item := range []struct{ kind, path string }{{"source", *source}, {"repo", *repo}} {
		if item.path == "" {
			continue
		}
		if err := agent.SetLocalGrant(*state, item.kind, item.path, *revoke); err != nil {
			return fmt.Errorf("%s: %w", item.kind, err)
		}
		fmt.Printf("%s: %s (revoke=%t)\n", item.kind, filepath.Clean(item.path), *revoke)
	}
	return nil
}
