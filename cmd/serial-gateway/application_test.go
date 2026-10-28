package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zisen123/serialgateway/internal/core"
)

func TestApplicationReadyAndCancellation(t *testing.T) {
	t.Chdir(t.TempDir())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(fmt.Sprintf("gateway: {http_port: %d}\nports: []\n", port)), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- runApplication(ctx, func() { close(ready) }, path, 0) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("startup: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("not ready")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop timed out")
	}
	ln, err = net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Fatalf("listener not closed: %v", err)
	}
	ln.Close()
}

func TestApplicationDiscoveryLifecycle(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			t.Chdir(t.TempDir())
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := ln.Addr().(*net.TCPAddr).Port
			_ = ln.Close()
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(fmt.Sprintf("gateway: {http_port: %d}\nserial_discovery: {enabled: %t, scan_interval: 2s, exclude: [COM3]}\n", port, enabled)), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ready, entered, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- runApplicationWithDiscovery(ctx, func() { close(ready) }, path, 0, func(ctx context.Context, runtime *core.Runtime) {
					defer close(exited)
					cfg := runtime.Config().SerialDiscovery
					if cfg.Enabled != enabled || cfg.ScanInterval != 2*time.Second || len(cfg.Exclude) != 1 || cfg.Exclude[0] != "COM3" {
						t.Error("main did not pass loaded discovery configuration to worker")
					}
					close(entered)
					<-ctx.Done()
					<-release // 确认 runApplication 等待 worker 结束。
				})
			}()
			select {
			case <-ready:
			case err := <-done:
				t.Fatalf("startup: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("main readiness waited for discovery worker")
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("main did not launch discovery worker")
			}
			cancel()
			select {
			case err := <-done:
				t.Fatalf("main returned before joining discovery: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			close(release)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("main did not cancel/join discovery")
			}
			select {
			case <-exited:
			default:
				t.Fatal("discovery goroutine not joined")
			}
		})
	}
}

func TestApplicationBindFailureDoesNotReportReady(t *testing.T) {
	t.Chdir(t.TempDir())
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ready := false
	err = runApplication(context.Background(), func() { ready = true }, filepath.Join(t.TempDir(), "missing.yaml"), ln.Addr().(*net.TCPAddr).Port)
	if err == nil || ready {
		t.Fatalf("bind failure accepted: err=%v ready=%v", err, ready)
	}
}
