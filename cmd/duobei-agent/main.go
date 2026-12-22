// Standalone agent: does not link the HTTP control plane or embedded console.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/ACnoway/duobei/internal/cli"
)

func main() {
	args := os.Args[1:]
	// Also accept the unified binary's syntax for existing service templates.
	if len(args) > 0 && args[0] == "agent" {
		args = args[1:]
	}
	if err := cli.RunAgent(context.Background(), args); err != nil {
		fmt.Fprintln(os.Stderr, "agent error:", err)
		os.Exit(1)
	}
}
