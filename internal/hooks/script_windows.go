//go:build windows

package hooks

import "os/exec"

func setupScriptProcess(cmd *exec.Cmd, runAs string) error {
	return nil
}

func killScriptProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
