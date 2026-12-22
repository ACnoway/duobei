//go:build !windows

package main

import "errors"

func installService() error { return errors.New("install-service requires the Windows installer") }
