//go:build !windows

package main

import "context"

// On Unix, including under launchd, the agent already handles SIGTERM.
func runAgentService(ctx context.Context, run func(context.Context) error) error {
	return run(ctx)
}
