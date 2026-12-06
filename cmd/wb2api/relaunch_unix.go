//go:build !windows

package main

import (
	"os"
	"syscall"
)

func relaunchBinary(exePath string) error {
	return syscall.Exec(exePath, os.Args, os.Environ())
}
