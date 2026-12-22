//go:build !linux && !darwin && !windows

package api

import "os"

func repositorySpace(*os.File) (*uint64, *uint64) { return nil, nil }
