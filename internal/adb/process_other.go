//go:build !windows

package adb

import (
	"errors"
	"os/exec"
	"path/filepath"
	"syscall"
)

func connectionRefused(err error) bool     { return errors.Is(err, syscall.ECONNREFUSED) }
func localExecutablePath(path string) bool { return filepath.IsAbs(path) }
func validateExecutableName(string) error  { return nil }
func configureProcess(cmd *exec.Cmd)       {}
