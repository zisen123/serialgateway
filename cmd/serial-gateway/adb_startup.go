package main

import (
	"context"
	"log/slog"
	"runtime"

	"github.com/zisen123/serialgateway/internal/adb"
	"github.com/zisen123/serialgateway/internal/config"
)

// 只为启动配置中的本机 ADB 转发补启动，不接管 LAN 目标或运行期新增隧道。
func needsLocalADB(cfg *config.Config) bool {
	t := cfg.AdbReverseTunnel
	return !cfg.ADBServer.Disabled && t.Host != "" &&
		(t.Kind == "" || t.Kind == "tcp") && (t.Mode == "" || t.Mode == "tcp") &&
		t.TargetHost == "127.0.0.1" && t.LocalPort == 5037
}

func ensureLocalADB(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	if runtime.GOOS != "windows" {
		logger.Info("local ADB auto-start skipped", "reason", "Windows only")
		return nil
	}
	return adb.Ensure(ctx, adb.Options{
		Disabled: cfg.ADBServer.Disabled, Executable: cfg.ADBServer.Executable,
		StartupTimeout: cfg.ADBServer.StartupTimeout,
	}, logger)
}
