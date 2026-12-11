//go:build windows

package adb

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func connectionRefused(err error) bool {
	return errors.Is(err, windows.WSAECONNREFUSED)
}

// 网络盘、UNC 和设备路径不参与自动程序发现，避免服务等待网络文件系统。
func localExecutablePath(path string) bool {
	volume := filepath.VolumeName(path)
	if !filepath.IsAbs(path) || len(volume) != 2 || volume[1] != ':' || strings.ContainsAny(path, "\x00") {
		return false
	}
	root, err := windows.UTF16PtrFromString(volume + `\`)
	if err != nil {
		return false
	}
	typeID := windows.GetDriveType(root)
	return typeID == windows.DRIVE_FIXED || typeID == windows.DRIVE_REMOVABLE || typeID == windows.DRIVE_RAMDISK
}

func validateExecutableName(path string) error {
	if !localExecutablePath(path) || !strings.EqualFold(filepath.Ext(path), ".exe") {
		return fmt.Errorf("ADB 程序必须为本地磁盘上的绝对 .exe 路径")
	}
	return nil
}

// 不为自动启动的 ADB 创建控制台窗口。
func configureProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
}
