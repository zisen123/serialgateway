//go:build windows

package adb

import (
	"debug/pe"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsConnectionRefused(t *testing.T) {
	err := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connectex", windows.WSAECONNREFUSED)}
	if !connectionRefused(err) {
		t.Fatal("未识别 Windows Winsock 拒绝连接")
	}
	if connectionRefused(errors.New("timeout")) || connectionRefused(windows.WSAETIMEDOUT) {
		t.Fatal("将其他错误当作无监听")
	}
}

func TestWindowsExecutableRestrictions(t *testing.T) {
	for _, path := range []string{`\\server\share\adb.exe`, `\\?\C:\tools\adb.exe`, `C:adb.exe`, `adb.exe`, `C:\tools\adb`, `C:\tools\adb.cmd`} {
		if err := validateExecutableName(path); err == nil {
			t.Fatalf("接受不安全路径: %q", path)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "adb.exe")
	copyTestBinary(t, path)
	f, err := pe.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	characteristics := f.FileHeader.Characteristics
	_ = f.Close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// COFF FileHeader 的 Characteristics 紧邻 PE signature 后第 18 字节。
	offset := int(binary.LittleEndian.Uint32(data[0x3c:])) + 4 + 18
	binary.LittleEndian.PutUint16(data[offset:], characteristics|pe.IMAGE_FILE_DLL)
	if err := os.WriteFile(path, data, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := validateExecutable(path); err == nil {
		t.Fatal("接受了 DLL")
	}
}
