//go:build windows

package main

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"
)

type serviceTestResult struct {
	specific bool
	code     uint32
}

type serviceTestHost struct {
	handler  *windowsServiceHandler
	requests chan svc.ChangeRequest
	changes  chan svc.Status
	result   chan serviceTestResult
	close    sync.Once
}

// 用普通通道模拟 SCM，不注册服务也不调用服务控制 API。
func newServiceTestHost(t *testing.T, run func(context.Context, func()) error) *serviceTestHost {
	t.Helper()
	host := &serviceTestHost{
		handler:  &windowsServiceHandler{run: run, checkpointInterval: 10 * time.Millisecond},
		requests: make(chan svc.ChangeRequest, 8),
		changes:  make(chan svc.Status, 128),
		result:   make(chan serviceTestResult, 1),
	}
	go func() {
		specific, code := host.handler.Execute(nil, host.requests, host.changes)
		host.result <- serviceTestResult{specific: specific, code: code}
	}()
	t.Cleanup(func() { host.close.Do(func() { close(host.requests) }) })
	return host
}

func (host *serviceTestHost) awaitStatus(t *testing.T, state svc.State) svc.Status {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case status := <-host.changes:
			if status.State == state {
				return status
			}
		case <-timer.C:
			t.Fatalf("等待服务状态 %v 超时", state)
			return svc.Status{}
		}
	}
}

func (host *serviceTestHost) awaitCheckpoint(t *testing.T, state svc.State, after uint32) svc.Status {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case status := <-host.changes:
			if status.State == state && status.CheckPoint > after {
				return status
			}
		case <-timer.C:
			t.Fatalf("等待服务状态 %v checkpoint 超过 %d 超时", state, after)
			return svc.Status{}
		}
	}
}

func (host *serviceTestHost) awaitResult(t *testing.T) serviceTestResult {
	t.Helper()
	select {
	case result := <-host.result:
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("等待服务退出超时")
		return serviceTestResult{}
	}
}

func awaitServiceSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatal("等待应用信号超时")
	}
}

func assertPendingServiceStatus(t *testing.T, status svc.Status) {
	t.Helper()
	if status.Accepts != 0 || status.CheckPoint == 0 || status.WaitHint == 0 {
		t.Fatalf("等待状态未正确报告进度: %+v", status)
	}
}

func TestWindowsServiceReadyStopAndShutdown(t *testing.T) {
	for _, command := range []svc.Cmd{svc.Stop, svc.Shutdown} {
		t.Run(map[svc.Cmd]string{svc.Stop: "stop", svc.Shutdown: "shutdown"}[command], func(t *testing.T) {
			start := make(chan struct{})
			canceled := make(chan struct{})
			cleanup := make(chan struct{})
			defer close(cleanup)
			host := newServiceTestHost(t, func(ctx context.Context, ready func()) error {
				select {
				case <-start:
				case <-ctx.Done():
					return ctx.Err()
				}
				ready()
				ready() // 就绪回调允许重复调用。
				<-ctx.Done()
				close(canceled)
				<-cleanup
				return ctx.Err()
			})

			initial := host.awaitStatus(t, svc.StartPending)
			assertPendingServiceStatus(t, initial)
			if initial.CheckPoint != 1 {
				t.Fatalf("初始 checkpoint = %d，预期 1", initial.CheckPoint)
			}
			host.requests <- svc.ChangeRequest{Cmd: svc.Interrogate}
			interrogated := host.awaitStatus(t, svc.StartPending)
			assertPendingServiceStatus(t, interrogated)
			host.awaitCheckpoint(t, svc.StartPending, initial.CheckPoint)

			close(start)
			running := host.awaitStatus(t, svc.Running)
			if running.Accepts != svc.AcceptStop|svc.AcceptShutdown || running.CheckPoint != 0 || running.WaitHint != 0 {
				t.Fatalf("Running 状态错误: %+v", running)
			}
			host.requests <- svc.ChangeRequest{Cmd: svc.Interrogate}
			if response := host.awaitStatus(t, svc.Running); response != running {
				t.Fatalf("Interrogate 未返回当前 Running 状态: %+v", response)
			}

			host.requests <- svc.ChangeRequest{Cmd: command}
			pending := host.awaitStatus(t, svc.StopPending)
			assertPendingServiceStatus(t, pending)
			awaitServiceSignal(t, canceled)
			host.requests <- svc.ChangeRequest{Cmd: svc.Interrogate}
			assertPendingServiceStatus(t, host.awaitStatus(t, svc.StopPending))
			host.awaitCheckpoint(t, svc.StopPending, pending.CheckPoint)
			select {
			case result := <-host.result:
				t.Fatalf("资源清理完成前提前退出: %+v", result)
			default:
			}
			cleanup <- struct{}{}
			if result := host.awaitResult(t); result.specific || result.code != 0 {
				t.Fatalf("正常停止应返回零: %+v", result)
			}
		})
	}
}

func TestWindowsServiceStartupFailure(t *testing.T) {
	failure := errors.New("HTTP bind failed")
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "error-before-ready", err: failure},
		{name: "nil-before-ready"},
		{name: "canceled-without-stop", err: context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			host := newServiceTestHost(t, func(context.Context, func()) error { return test.err })
			assertPendingServiceStatus(t, host.awaitStatus(t, svc.StartPending))
			if result := host.awaitResult(t); !result.specific || result.code == 0 {
				t.Fatalf("启动阶段提前结束必须非零: %+v", result)
			}
			if test.err != nil && !errors.Is(host.handler.err, test.err) {
				t.Fatalf("未保留启动错误: %v", host.handler.err)
			}
			for len(host.changes) > 0 {
				if status := <-host.changes; status.State == svc.Running {
					t.Fatalf("未 ready 就报告 Running: %+v", status)
				}
			}
		})
	}
}

func TestWindowsServiceUnexpectedExit(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "nil"},
		{name: "error", err: errors.New("HTTP server stopped")},
		{name: "canceled-without-stop", err: context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			exit := make(chan struct{})
			defer close(exit)
			host := newServiceTestHost(t, func(ctx context.Context, ready func()) error {
				ready()
				select {
				case <-exit:
					return test.err
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			host.awaitStatus(t, svc.Running)
			exit <- struct{}{}
			if result := host.awaitResult(t); !result.specific || result.code == 0 {
				t.Fatalf("未 Stop 的退出必须非零: %+v", result)
			}
		})
	}
}

func TestWindowsServiceStopResult(t *testing.T) {
	failure := errors.New("resource cleanup failed")
	for _, test := range []struct {
		name string
		err  error
		fail bool
	}{
		{name: "nil"},
		{name: "canceled", err: context.Canceled},
		{name: "cleanup-error", err: failure, fail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			host := newServiceTestHost(t, func(ctx context.Context, ready func()) error {
				ready()
				<-ctx.Done()
				return test.err
			})
			host.awaitStatus(t, svc.Running)
			host.requests <- svc.ChangeRequest{Cmd: svc.Stop}
			host.awaitStatus(t, svc.StopPending)
			result := host.awaitResult(t)
			if (result.code != 0) != test.fail || result.specific != test.fail {
				t.Fatalf("停止结果与清理结果不符: %+v", result)
			}
			if test.fail && !errors.Is(host.handler.err, test.err) {
				t.Fatalf("未保留清理错误: %v", host.handler.err)
			}
		})
	}
}

func TestWindowsServiceStopBeforeReady(t *testing.T) {
	host := newServiceTestHost(t, func(ctx context.Context, ready func()) error {
		<-ctx.Done()
		ready() // 停止后迟到的回调不能再次报告 Running，也不能关闭 nil 通道。
		ready()
		return ctx.Err()
	})
	host.awaitStatus(t, svc.StartPending)
	host.requests <- svc.ChangeRequest{Cmd: svc.Stop}
	host.awaitStatus(t, svc.StopPending)
	if result := host.awaitResult(t); result.code != 0 {
		t.Fatalf("启动期间正常 Stop 应返回零: %+v", result)
	}
	for len(host.changes) > 0 {
		if status := <-host.changes; status.State == svc.Running {
			t.Fatalf("停止后不能再报告 Running: %+v", status)
		}
	}
}

func TestWindowsServiceClosedControlChannel(t *testing.T) {
	canceled := make(chan struct{})
	cleanup := make(chan struct{})
	defer close(cleanup)
	host := newServiceTestHost(t, func(ctx context.Context, ready func()) error {
		ready()
		<-ctx.Done()
		close(canceled)
		<-cleanup
		return ctx.Err()
	})
	host.awaitStatus(t, svc.Running)
	host.close.Do(func() { close(host.requests) })
	pending := host.awaitStatus(t, svc.StopPending)
	awaitServiceSignal(t, canceled)
	progress := host.awaitStatus(t, svc.StopPending)
	if progress.CheckPoint <= pending.CheckPoint {
		t.Fatalf("控制通道关闭后仍应报告清理进度: %+v", progress)
	}
	select {
	case result := <-host.result:
		t.Fatalf("控制通道关闭时未等待清理: %+v", result)
	default:
	}
	cleanup <- struct{}{}
	if result := host.awaitResult(t); !result.specific || result.code == 0 {
		t.Fatalf("SCM 通道异常关闭应非零: %+v", result)
	}
}

func TestWindowsServiceBlockedStatusStillCancels(t *testing.T) {
	requests := make(chan svc.ChangeRequest)
	changes := make(chan svc.Status)
	result := make(chan serviceTestResult, 1)
	canceled := make(chan struct{})
	readySent := make(chan struct{})
	handler := &windowsServiceHandler{run: func(ctx context.Context, ready func()) error {
		ready()
		close(readySent)
		<-ctx.Done()
		close(canceled)
		return ctx.Err()
	}}
	go func() {
		specific, code := handler.Execute(nil, requests, changes)
		result <- serviceTestResult{specific: specific, code: code}
	}()
	select {
	case status := <-changes:
		if status.State != svc.StartPending {
			t.Fatalf("初始状态应为 StartPending: %+v", status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("初始状态超时")
	}
	awaitServiceSignal(t, readySent)
	// 不接收 Running，让状态发送阻塞；Stop 仍必须立即触发取消。
	select {
	case requests <- svc.ChangeRequest{Cmd: svc.Stop}:
	case <-time.After(2 * time.Second):
		t.Fatal("状态发送阻塞时无法接收 Stop")
	}
	awaitServiceSignal(t, canceled)
	select {
	case status := <-changes:
		if status.State != svc.StopPending {
			t.Fatalf("Stop 之后应报告 StopPending: %+v", status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StopPending 超时")
	}
	select {
	case exit := <-result:
		if exit.code != 0 {
			t.Fatalf("正常 Stop 应返回零: %+v", exit)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("停止超时")
	}
}

func TestWindowsPlatformConfigPathConsoleUnchanged(t *testing.T) {
	isService, err := svc.IsWindowsService()
	if err != nil {
		t.Fatal(err)
	}
	if isService {
		t.Skip("此测试要求普通控制台进程")
	}
	before, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	const path = `relative\serial-gateway.yaml`
	got, err := platformConfigPath(path)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if got != path || after != before {
		t.Fatalf("CLI 不应修改路径/目录: path=%q cwd=%q，原 cwd=%q", got, after, before)
	}
}
