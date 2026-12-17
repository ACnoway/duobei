//go:build !windows

package hooks

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"syscall"
)

func setupScriptProcess(cmd *exec.Cmd, runAs string) error {
	attr := &syscall.SysProcAttr{Setpgid: true}
	if runAs != "" && os.Geteuid() == 0 {
		u, err := user.Lookup(runAs)
		if err != nil {
			return fmt.Errorf("lookup runAs user %q: %w", runAs, err)
		}
		uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
		gid, err2 := strconv.ParseUint(u.Gid, 10, 32)
		if err1 != nil || err2 != nil {
			return fmt.Errorf("invalid uid/gid for %q", runAs)
		}
		attr.Credential = &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
	}
	cmd.SysProcAttr = attr
	return nil
}

func killScriptProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}
