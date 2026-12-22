//go:build linux || darwin

package api

import (
	"os"

	"golang.org/x/sys/unix"
)

func repositorySpace(dir *os.File) (*uint64, *uint64) {
	var stat unix.Statfs_t
	if unix.Fstatfs(int(dir.Fd()), &stat) != nil || stat.Bsize <= 0 {
		return nil, nil
	}
	free := uint64(stat.Bavail) * uint64(stat.Bsize)
	total := uint64(stat.Blocks) * uint64(stat.Bsize)
	if free > total || total == 0 {
		return nil, nil
	}
	return &free, &total
}
