package adb

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 测试进程自身作为假 adb；只记录参数和环境，不访问任何端口。
func TestMain(m *testing.M) {
	if os.Getenv("SERIALGATEWAY_ADB_HELPER") == "1" {
		data, _ := json.Marshal(struct {
			Args []string
			Env  []string
		}{os.Args[1:], os.Environ()})
		_ = os.WriteFile(os.Getenv("SERIALGATEWAY_ADB_CAPTURE"), data, 0600)
		if os.Getenv("SERIALGATEWAY_ADB_WAIT") == "1" {
			time.Sleep(10 * time.Second)
		}
		if os.Getenv("SERIALGATEWAY_ADB_FAIL") == "1" {
			os.Exit(7)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func listenTestPort(t *testing.T) net.Listener {
	t.Helper()
	for {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		if port != 5037 && port != 15037 {
			return ln
		}
		_ = ln.Close()
	}
}

func fakeListener(t *testing.T, response string, delay time.Duration) (string, func()) {
	t.Helper()
	ln := listenTestPort(t)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				request := make([]byte, len("000chost:version"))
				if _, err := io.ReadFull(conn, request); err != nil || string(request) != "000chost:version" {
					return
				}
				if delay > 0 {
					time.Sleep(delay)
				}
				_, _ = io.WriteString(conn, response)
			}()
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close(); wg.Wait() }
}

func unusedEndpoint(t *testing.T) string {
	t.Helper()
	ln := listenTestPort(t)
	endpoint := ln.Addr().String()
	_ = ln.Close()
	return endpoint
}

func testDependencies(endpoint string, launches *atomic.Int32) dependencies {
	return dependencies{
		endpoint: endpoint,
		locate:   func(string) (string, error) { return "/fake/adb", nil },
		run:      func(context.Context, string) error { launches.Add(1); return nil },
	}
}

func TestExistingServerIsReused(t *testing.T) {
	endpoint, closeServer := fakeListener(t, "OKAY0004002A", 0)
	defer closeServer()
	var launches atomic.Int32
	dep := testDependencies(endpoint, &launches)
	dep.locate = func(string) (string, error) { t.Error("不应查找程序"); return "", nil }
	for i := 0; i < 3; i++ {
		if err := ensure(context.Background(), Options{}, nil, dep); err != nil {
			t.Fatal(err)
		}
	}
	if launches.Load() != 0 {
		t.Fatal("已有服务时不应启动进程")
	}
}

func TestInvalidServiceNeverStarts(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		delay          time.Duration
	}{
		{"other-service", "HTTP/1.1 200", 0},
		{"fail", "FAIL0004oops", 0},
		{"eof", "OKAY", 0},
		{"bad-version", "OKAY0004zzzz", 0},
		{"timeout", "OKAY00040029", 200 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint, closeServer := fakeListener(t, tc.response, tc.delay)
			defer closeServer()
			var launches atomic.Int32
			err := ensure(context.Background(), Options{StartupTimeout: 100 * time.Millisecond}, nil, testDependencies(endpoint, &launches))
			if err == nil || launches.Load() != 0 {
				t.Fatalf("错误=%v，启动次数=%d", err, launches.Load())
			}
		})
	}
}

func TestStartupAndReady(t *testing.T) {
	endpoint := unusedEndpoint(t)
	var launches atomic.Int32
	dep := testDependencies(endpoint, &launches)
	var stop func()
	dep.run = func(ctx context.Context, path string) error {
		launches.Add(1)
		ln, err := net.Listen("tcp", endpoint)
		if err != nil {
			return err
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				request := make([]byte, len("000chost:version"))
				_, _ = io.ReadFull(conn, request)
				_, _ = io.WriteString(conn, "OKAY00040001")
				_ = conn.Close()
			}
		}()
		stop = func() { _ = ln.Close(); wg.Wait() }
		return nil
	}
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	results := make(chan error, 6)
	for i := 0; i < cap(results); i++ {
		go func() { results <- ensure(context.Background(), Options{}, nil, dep) }()
	}
	for i := 0; i < cap(results); i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if launches.Load() != 1 {
		t.Fatalf("启动次数=%d", launches.Load())
	}
}

func TestStartupFailureAndNotReady(t *testing.T) {
	for _, fail := range []bool{true, false} {
		t.Run(map[bool]string{true: "launcher-failed", false: "not-ready"}[fail], func(t *testing.T) {
			var launches atomic.Int32
			dep := testDependencies(unusedEndpoint(t), &launches)
			if fail {
				dep.run = func(context.Context, string) error { launches.Add(1); return errors.New("退出失败") }
			}
			err := ensure(context.Background(), Options{StartupTimeout: 150 * time.Millisecond}, nil, dep)
			if err == nil || launches.Load() != 1 {
				t.Fatalf("错误=%v，启动次数=%d", err, launches.Load())
			}
			if !fail && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
		})
	}
}

func TestInterruptedLauncherReportsServerState(t *testing.T) {
	endpoint := unusedEndpoint(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var launches atomic.Int32
	dep := testDependencies(endpoint, &launches)
	var stop func()
	dep.run = func(context.Context, string) error {
		launches.Add(1)
		ln, err := net.Listen("tcp", endpoint)
		if err != nil {
			return err
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			request := make([]byte, len("000chost:version"))
			_, _ = io.ReadFull(conn, request)
			_, _ = io.WriteString(conn, "OKAY00040001")
		}()
		stop = func() { _ = ln.Close(); wg.Wait() }
		cancel()
		return context.Canceled
	}
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	err := ensure(ctx, Options{}, nil, dep)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "ADB 服务已响应") {
		t.Fatalf("取消或状态报告错误: %v", err)
	}
	if launches.Load() != 1 {
		t.Fatalf("启动次数=%d", launches.Load())
	}
}

func TestDisabledAndCancelled(t *testing.T) {
	var launches atomic.Int32
	dep := testDependencies(unusedEndpoint(t), &launches)
	if err := ensure(context.Background(), Options{Disabled: true}, nil, dep); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ensure(ctx, Options{}, nil, dep); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if launches.Load() != 0 {
		t.Fatal("意外启动")
	}
	dep.locate = func(string) (string, error) { cancel(); return "/fake/adb", nil }
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	if err := ensure(ctx, Options{}, nil, dep); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if launches.Load() != 0 {
		t.Fatal("取消后仍启动")
	}
}

func copyTestBinary(t *testing.T, path string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestExecutableSelection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "adb.exe")
	copyTestBinary(t, path)
	if got, err := locateExecutable(path); err != nil || got != path {
		t.Fatalf("%s %v", got, err)
	}
	if _, err := locateExecutable("adb.exe"); err == nil {
		t.Fatal("接受了相对路径")
	}
	if _, err := locateExecutable(dir); err == nil {
		t.Fatal("接受了目录")
	}
	script := filepath.Join(dir, "script.exe")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := locateExecutable(script); err == nil {
		t.Fatal("接受了脚本")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(self), "adb.exe")); err == nil {
		t.Skip("测试程序旁已存在 adb.exe")
	}
	t.Setenv("PATH", strings.Join([]string{".", "relative", dir}, string(os.PathListSeparator)))
	if got, err := locateExecutable(""); err != nil || got != path {
		t.Fatalf("%s %v", got, err)
	}
	t.Setenv("PATH", strings.Join([]string{".", "relative"}, string(os.PathListSeparator)))
	if _, err := locateExecutable(""); err == nil {
		t.Fatal("接受了相对 PATH")
	}
}

func TestLauncherArgumentsEnvironmentAndCancellation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "path with spaces")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "adb.exe")
	copyTestBinary(t, path)
	if _, err := validateExecutable(path); err != nil {
		t.Fatal(err)
	}
	capture := filepath.Join(dir, "capture.json")
	t.Setenv("SERIALGATEWAY_ADB_HELPER", "1")
	t.Setenv("SERIALGATEWAY_ADB_CAPTURE", capture)
	t.Setenv("SERIALGATEWAY_KEEP", "keep")
	for _, key := range []string{"ADB_SERVER_SOCKET", "ANDROID_ADB_SERVER_PORT", "ANDROID_ADB_SERVER_ADDRESS", "ADB_SERVER_PORT", "ADB_SERVER_ADDRESS", "ADB_TRACE"} {
		t.Setenv(key, "sensitive")
	}
	if err := runLauncher(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Args []string
		Env  []string
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Args, []string{"-L", "tcp:localhost:5037", "server"}) {
		t.Fatalf("参数 %q", got.Args)
	}
	seenKeep := false
	for _, entry := range got.Env {
		name, _, _ := strings.Cut(entry, "=")
		if name == "SERIALGATEWAY_KEEP" {
			seenKeep = true
		}
		switch strings.ToUpper(name) {
		case "ADB_SERVER_SOCKET", "ANDROID_ADB_SERVER_PORT", "ANDROID_ADB_SERVER_ADDRESS", "ADB_SERVER_PORT", "ADB_SERVER_ADDRESS", "ADB_TRACE":
			t.Fatalf("环境变量未清除: %s", name)
		}
	}
	if !seenKeep {
		t.Fatal("其他环境变量丢失")
	}
	t.Setenv("SERIALGATEWAY_ADB_FAIL", "1")
	if err := runLauncher(context.Background(), path); err == nil {
		t.Fatal("启动器失败被忽略")
	}
	t.Setenv("SERIALGATEWAY_ADB_FAIL", "")
	t.Setenv("SERIALGATEWAY_ADB_WAIT", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := runLauncher(ctx, path); err == nil || ctx.Err() == nil {
		t.Fatalf("取消结果 %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("启动器未及时停止")
	}
}

func TestCleanEnvironmentCaseInsensitive(t *testing.T) {
	got := cleanEnvironment([]string{"adb_server_socket=x", "aNdRoId_AdB_sErVeR_pOrT=x", "ADB_TRACE=x", "KEEP=value"})
	if !reflect.DeepEqual(got, []string{"KEEP=value"}) {
		t.Fatalf("%q", got)
	}
}
