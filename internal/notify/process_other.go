//go:build !windows

package notify

import (
	"errors"
	"os/exec"
)

// configureToastCommand 在非 Windows 平台明确返回不支持，避免启动 PowerShell。
func configureToastCommand(cmd *exec.Cmd) error {
	return errors.New("toast notifications are only supported on Windows")
}
