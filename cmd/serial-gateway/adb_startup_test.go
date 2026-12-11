package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/core"
)

func TestNeedsLocalADB(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*config.Config)
		want   bool
	}{
		{"enabled", func(*config.Config) {}, true},
		{"disabled", func(c *config.Config) { c.ADBServer.Disabled = true }, false},
		{"no tunnel", func(c *config.Config) { c.AdbReverseTunnel.Host = "" }, false},
		{"LAN target", func(c *config.Config) { c.AdbReverseTunnel.TargetHost = "192.168.1.10" }, false},
		{"other port", func(c *config.Config) { c.AdbReverseTunnel.LocalPort = 5038 }, false},
		{"local forward", func(c *config.Config) { c.AdbReverseTunnel.Kind = "local_forward" }, false},
		{"serial", func(c *config.Config) { c.AdbReverseTunnel.Kind = "serial_ssh" }, false},
		{"proxy", func(c *config.Config) { c.AdbReverseTunnel.Mode = "ssh_proxy" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{AdbReverseTunnel: config.ReverseTunnelConfig{Host: "relay.example"}}
			config.ApplyDefaults(cfg)
			tc.change(cfg)
			if got := needsLocalADB(cfg); got != tc.want {
				t.Fatalf("needsLocalADB=%t want=%t", got, tc.want)
			}
		})
	}
}

func TestApplicationADBStartupLifecycle(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(fmt.Sprint(disabled), func(t *testing.T) {
			t.Chdir(t.TempDir())
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := ln.Addr().(*net.TCPAddr).Port
			_ = ln.Close()
			path := filepath.Join(t.TempDir(), "config.yaml")
			// 使用合法空串口逻辑配置；测试 ensure 注入，不访问真实 ADB。
			yaml := fmt.Sprintf("gateway: {http_port: %d}\nadb_server: {disabled: %t, executable: '/test/adb.exe', startup_timeout: 2s}\nadb_reverse_tunnel: {host: '127.0.0.1', port: 1, user: test, password: test, bind_address: '127.0.0.1'}\n", port, disabled)
			if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ready, entered, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
				cancel()
			}()
			go func() {
				done <- runApplicationWithWorkers(ctx, func() { close(ready) }, path, 0,
					func(ctx context.Context, _ *core.Runtime) { <-ctx.Done() },
					func(ctx context.Context, cfg *config.Config, _ *slog.Logger) error {
						defer close(exited)
						if cfg.ADBServer.Executable != "/test/adb.exe" || cfg.ADBServer.StartupTimeout != 2*time.Second {
							t.Error("ADB 启动配置未传入")
						}
						close(entered)
						<-ctx.Done()
						<-release
						return ctx.Err()
					})
			}()
			select {
			case <-ready:
			case err := <-done:
				t.Fatalf("startup=%v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("就绪被 ADB 检查阻塞")
			}
			if !disabled {
				select {
				case <-entered:
				case <-time.After(time.Second):
					t.Fatal("未启动 ADB worker")
				}
			} else {
				select {
				case <-entered:
					t.Fatal("disabled 仍启动 ADB worker")
				default:
				}
			}
			cancel()
			if !disabled {
				select {
				case err := <-done:
					t.Fatalf("未等待 worker 退出: %v", err)
				case <-time.After(20 * time.Millisecond):
				}
			}
			close(release)
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("停止时未取消并等待 ADB 检查")
			}
			if !disabled {
				select {
				case <-exited:
				default:
					t.Fatal("ADB worker 未结束")
				}
			}
		})
	}
}

func TestApplicationADBFailureKeepsGatewayRunning(t *testing.T) {
	t.Chdir(t.TempDir())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	path := filepath.Join(t.TempDir(), "config.yaml")
	yaml := fmt.Sprintf("gateway: {http_port: %d}\nadb_reverse_tunnel: {host: '127.0.0.1', port: 1, user: test, password: test}\n", port)
	if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready, entered := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runApplicationWithWorkers(ctx, func() { close(ready) }, path, 0,
			func(ctx context.Context, _ *core.Runtime) { <-ctx.Done() },
			func(context.Context, *config.Config, *slog.Logger) error {
				close(entered)
				return errors.New("fake ADB failure")
			})
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("未调用 ADB 检查")
	}
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("ADB 失败导致退出: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("未就绪")
	}
	select {
	case err := <-done:
		t.Fatalf("ADB 失败导致退出: %v", err)
	default:
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("未停止")
	}
}
