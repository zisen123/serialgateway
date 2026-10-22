//go:build !windows

package main

import "context"

// 非 Windows 平台仍由控制台信号管理运行生命周期。
func runHost(run func(context.Context, func()) error) error {
	return runConsole(run)
}

// 控制台沿用调用者提供的配置路径和当前工作目录。
func platformConfigPath(path string) (string, error) {
	return path, nil
}
