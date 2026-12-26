//go:build unix

package agent

import (
	"os"
	"syscall"
)

// O_EXCL and 0600 at creation, subject only to a more restrictive umask.
func privateRestoreFile(*os.File) bool { return true }

func privateRestoreDir(dir *os.Root, grant bool) bool {
	info, err := dir.Stat(".")
	if err != nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) {
		return false
	}
	// Inside a private root, ordinary 0755 descendants are fine, but
	// nobody else may be able to replace entries during extraction.
	mode := info.Mode().Perm()
	return mode == 0700 || (!grant && mode&0722 == 0700)
}
