//go:build windows

package notify

import (
	"os/exec"
	"syscall"
)

// configureToastCommand 隐藏 PowerShell 窗口，保持 Windows 通知行为不变。
func configureToastCommand(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return nil
}
