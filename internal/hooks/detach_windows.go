//go:build windows

package hooks

import (
	"os"
	"os/exec"
)

func detachProcess(cmd *exec.Cmd) {}

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	return err == nil && p != nil
}
