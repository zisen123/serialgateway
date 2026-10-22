//go:build !windows

package notify

import "testing"

// 非 Windows 即使未安装 PowerShell，也明确返回平台不支持错误。
func TestShow_UnsupportedPlatform(t *testing.T) {
	t.Setenv("PATH", "")
	err := Show("中文标题", "中文内容", DurationShort)
	if err == nil || err.Error() != "toast notifications are only supported on Windows" {
		t.Fatalf("Expected unsupported platform error, got: %v", err)
	}
}
