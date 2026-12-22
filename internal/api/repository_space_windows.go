package api

import (
	"os"

	"golang.org/x/sys/windows"
)

func repositorySpace(dir *os.File) (*uint64, *uint64) {
	path, err := windows.UTF16PtrFromString(dir.Name())
	var free, total uint64
	if err != nil || windows.GetDiskFreeSpaceEx(path, &free, &total, nil) != nil || total == 0 {
		return nil, nil
	}
	return &free, &total
}
