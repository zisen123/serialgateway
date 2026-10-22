//go:build windows

package notify

import (
	"os/exec"
	"testing"
)

// Windows 仍使用隐藏窗口设置，测试不启动 PowerShell。
func TestConfigureToastCommand_HidesWindow(t *testing.T) {
	cmd := exec.Command("PowerShell")
	if err := configureToastCommand(cmd); err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.HideWindow {
		t.Fatal("Expected PowerShell window to be hidden")
	}
}
