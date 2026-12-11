// Package adb 负责在本机没有 ADB server 时安全地启动它。
package adb

import (
	"context"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	serverAddress   = "127.0.0.1:5037"
	launcherAddress = "localhost:5037"
	defaultTimeout  = 10 * time.Second
	probeTimeout    = time.Second
	pollInterval    = 100 * time.Millisecond
)

// Options 控制本机 ADB server 的启动，不影响已有服务。
type Options struct {
	Disabled       bool
	Executable     string
	StartupTimeout time.Duration
}

// gate 避免同一进程内多个调用同时启动 server；等待也受调用方上下文限制。
var gate = make(chan struct{}, 1)

// 仅拨号阶段的 ECONNREFUSED 才代表监听端口未被占用。
var errNotListening = errors.New("ADB 端口拒绝连接")

type dependencies struct {
	endpoint string
	locate   func(string) (string, error)
	run      func(context.Context, string) error
}

// Ensure 复用已有 ADB server，仅在端口明确拒绝连接时启动本机 server。
// 取消只终止本次启动器，不主动停止其他 server；新 daemon 的状态可能未知。
func Ensure(ctx context.Context, options Options, logger *slog.Logger) error {
	return ensure(ctx, options, logger, dependencies{
		endpoint: serverAddress,
		locate:   locateExecutable,
		run:      runLauncher,
	})
}

func ensure(ctx context.Context, options Options, logger *slog.Logger, dep dependencies) error {
	if options.Disabled {
		return nil
	}
	timeout := options.StartupTimeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	err := probe(ctx, dep.endpoint)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return nil
	}
	if !errors.Is(err, errNotListening) {
		return fmt.Errorf("ADB 服务探测失败，未启动: %w", err)
	}

	path, err := dep.locate(options.Executable)
	if err != nil {
		return fmt.Errorf("查找 ADB 程序: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if logger != nil {
		logger.Info("Starting local ADB server")
	}
	if err := dep.run(ctx, path); err != nil {
		if ctx.Err() != nil {
			return interrupted(ctx, dep.endpoint)
		}
		return fmt.Errorf("启动 ADB server 失败: %w", err)
	}

	for {
		if ctx.Err() != nil {
			return interrupted(ctx, dep.endpoint)
		}
		err := probe(ctx, dep.endpoint)
		if ctx.Err() != nil {
			return interrupted(ctx, dep.endpoint)
		}
		if err == nil {
			return nil
		}
		if !errors.Is(err, errNotListening) {
			return fmt.Errorf("启动后 ADB 服务探测失败: %w", err)
		}
		timer := time.NewTimer(pollInterval)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return interrupted(ctx, dep.endpoint)
		}
	}
}

// 启动器被取消后只读复探，不改变原超时或取消结果。
func interrupted(ctx context.Context, endpoint string) error {
	checkCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	err := probe(checkCtx, endpoint)
	status := "当前服务状态不明"
	if err == nil {
		status = "ADB 服务已响应，设备授权状态未知"
	} else if errors.Is(err, errNotListening) {
		status = "端口拒绝连接，当前未发现监听"
	}
	return fmt.Errorf("启动中断，%s: %w", status, ctx.Err())
}

// probe 只接受 host:version 的完整、合法应答，避免将其他服务当作 ADB。
func probe(ctx context.Context, endpoint string) error {
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(probeCtx, "tcp", endpoint)
	if err != nil {
		if connectionRefused(err) {
			return errors.Join(errNotListening, err)
		}
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(probeCtx, func() { _ = conn.Close() })
	defer stop()
	if deadline, ok := probeCtx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(conn, "000chost:version"); err != nil {
		return fmt.Errorf("写入 host:version: %w", err)
	}
	var response [12]byte
	if _, err := io.ReadFull(conn, response[:]); err != nil {
		return fmt.Errorf("读取 host:version: %w", err)
	}
	if string(response[:8]) != "OKAY0004" {
		return errors.New("非 ADB host:version 应答")
	}
	for _, c := range response[8:] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return errors.New("ADB 版本应答不是十六进制")
		}
	}
	return nil
}

// locateExecutable 不搜索相对路径或 PATH 中的当前目录。
func locateExecutable(explicit string) (string, error) {
	if explicit != "" {
		return validateExecutable(explicit)
	}
	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("获取程序路径: %w", err)
	}
	candidate := filepath.Join(filepath.Dir(self), "adb.exe")
	if !localExecutablePath(candidate) {
		return "", errors.New("网关程序目录不在本地磁盘，请配置本地 ADB 路径")
	}
	if _, err := os.Stat(candidate); err == nil {
		return validateExecutable(candidate)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	cwd, err := os.Stat(".")
	if err != nil {
		return "", fmt.Errorf("检查当前目录: %w", err)
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if !localExecutablePath(dir) {
			continue
		}
		if info, err := os.Stat(dir); err != nil || os.SameFile(cwd, info) {
			continue
		}
		candidate = filepath.Join(dir, "adb.exe")
		if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return "", err
		}
		return validateExecutable(candidate)
	}
	return "", errors.New("未在程序目录或绝对 PATH 目录找到 adb.exe")
}

// validateExecutable 拒绝脚本和非普通文件，避免将 PATH 条目当作 shell 执行。
func validateExecutable(path string) (string, error) {
	if err := validateExecutableName(path); err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("ADB 程序路径必须为绝对路径")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("ADB 程序必须为普通文件")
	}
	// 解析本平台的可执行文件格式，拒绝批处理、shell 和其他脚本。
	switch runtime.GOOS {
	case "windows":
		f, err := pe.Open(path)
		if err != nil {
			return "", fmt.Errorf("ADB 程序不是有效 PE 文件: %w", err)
		}
		characteristics := f.FileHeader.Characteristics
		_ = f.Close()
		if characteristics&pe.IMAGE_FILE_EXECUTABLE_IMAGE == 0 || characteristics&pe.IMAGE_FILE_DLL != 0 {
			return "", errors.New("ADB PE 文件必须是 EXE，不能是 DLL")
		}
	case "linux":
		f, err := elf.Open(path)
		if err != nil {
			return "", fmt.Errorf("ADB 程序不是有效 ELF 文件: %w", err)
		}
		_ = f.Close()
	case "darwin":
		f, err := macho.Open(path)
		if err != nil {
			return "", fmt.Errorf("ADB 程序不是有效 Mach-O 文件: %w", err)
		}
		_ = f.Close()
	default:
		return "", fmt.Errorf("不支持在 %s 验证 ADB 可执行文件", runtime.GOOS)
	}
	return filepath.Clean(path), nil
}

func runLauncher(ctx context.Context, path string) error {
	cmd := exec.CommandContext(ctx, path, "-L", "tcp:"+launcherAddress, "server")
	if cmd.Path != path {
		return errors.New("ADB 启动器路径与已验证路径不一致")
	}
	cmd.Env = cleanEnvironment(os.Environ())
	// 使用空设备而非管道，守护进程继承句柄也不会使 Wait 等待输出。
	cmd.WaitDelay = time.Second
	configureProcess(cmd)
	return cmd.Run()
}

func cleanEnvironment(env []string) []string {
	result := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(name) {
		case "ADB_SERVER_SOCKET", "ANDROID_ADB_SERVER_PORT", "ANDROID_ADB_SERVER_ADDRESS", "ADB_SERVER_PORT", "ADB_SERVER_ADDRESS", "ADB_TRACE":
			continue
		}
		result = append(result, entry)
	}
	return result
}
