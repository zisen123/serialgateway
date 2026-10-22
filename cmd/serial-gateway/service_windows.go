//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/windows/svc"
)

const serviceCheckpointInterval = time.Second
const serviceWaitHint uint32 = 10_000

// Windows 控制台沿用信号处理，SCM 启动则交给原生服务调度器。
func runHost(run func(context.Context, func()) error) error {
	isService, err := svc.IsWindowsService()
	if err != nil {
		return fmt.Errorf("detect Windows service: %w", err)
	}
	if !isService {
		return runConsole(run)
	}

	handler := &windowsServiceHandler{run: run}
	if err := svc.Run("SerialGateway", handler); err != nil {
		return fmt.Errorf("run Windows service: %w", err)
	}
	handler.mu.Lock()
	defer handler.mu.Unlock()
	return handler.err
}

// SCM 的默认目录可能是 System32；配置相对路径必须先按可执行文件定位。
// 服务的日志、主机密钥等相对路径统一以配置目录为基准，CLI 不改变目录。
func platformConfigPath(path string) (string, error) {
	isService, err := svc.IsWindowsService()
	if err != nil {
		return "", fmt.Errorf("detect Windows service: %w", err)
	}
	if !isService {
		return path, nil
	}
	if !filepath.IsAbs(path) {
		executable, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("locate service executable: %w", err)
		}
		path = filepath.Join(filepath.Dir(executable), path)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve service config path: %w", err)
	}
	if err := os.Chdir(filepath.Dir(path)); err != nil {
		return "", fmt.Errorf("set service config directory: %w", err)
	}
	return path, nil
}

type windowsServiceHandler struct {
	run                func(context.Context, func()) error
	checkpointInterval time.Duration // 测试可缩短间隔，不需要真实 SCM。
	mu                 sync.Mutex
	err                error
}

func (h *windowsServiceHandler) finish(err error) (bool, uint32) {
	h.mu.Lock()
	h.err = err
	h.mu.Unlock()
	if err != nil {
		return true, 1
	}
	return false, 0
}

// Execute 只通过 context 取消应用；返回前必须等待应用完成资源清理。
func (h *windowsServiceHandler) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	status := svc.Status{State: svc.StartPending, CheckPoint: 1, WaitHint: serviceWaitHint}
	changes <- status

	readySignal := make(chan struct{})
	var ready <-chan struct{} = readySignal
	var readyOnce sync.Once
	done := make(chan error, 1)
	go func() {
		done <- h.run(ctx, func() { readyOnce.Do(func() { close(readySignal) }) })
	}()

	interval := h.checkpointInterval
	if interval <= 0 {
		interval = serviceCheckpointInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var statusChanges chan<- svc.Status
	var stopping, controlsClosed, completed bool
	var runErr error
	beginStop := func() {
		if stopping {
			return
		}
		stopping = true
		ready = nil
		cancel()
		status = svc.Status{State: svc.StopPending, CheckPoint: 1, WaitHint: serviceWaitHint}
		statusChanges = changes
	}

	for {
		// 保证 StopPending 已报告，再把最终结果交给 svc（由其发送 Stopped）。
		if completed && statusChanges == nil {
			if controlsClosed {
				return h.finish(errors.Join(errors.New("Windows service control channel closed"), runErr))
			}
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				return h.finish(fmt.Errorf("stop Windows service: %w", runErr))
			}
			return h.finish(nil)
		}
		select {
		case statusChanges <- status:
			statusChanges = nil
		case <-ready:
			ready = nil
			status = svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
			statusChanges = changes
		case err := <-done:
			if !stopping {
				if err == nil {
					err = errors.New("application exited without a service stop request")
				}
				return h.finish(fmt.Errorf("Windows service exited unexpectedly: %w", err))
			}
			runErr = err
			completed = true
			done = nil
			ticker.Stop()
		case request, ok := <-requests:
			if !ok {
				// 禁用已关闭通道，避免空读忙循环；仍等应用收到取消后退出。
				requests = nil
				controlsClosed = true
				beginStop()
				continue
			}
			switch request.Cmd {
			case svc.Interrogate:
				statusChanges = changes
			case svc.Stop, svc.Shutdown:
				beginStop()
			}
		case <-ticker.C:
			if !completed && (status.State == svc.StartPending || status.State == svc.StopPending) {
				status.CheckPoint++
				statusChanges = changes
			}
		}
	}
}
