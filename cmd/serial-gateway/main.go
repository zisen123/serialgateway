package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/core"
	sgwhttp "github.com/zisen123/serialgateway/internal/http"
	sgwlog "github.com/zisen123/serialgateway/internal/log"
	"github.com/zisen123/serialgateway/internal/tunnel"
)

func main() {
	configPath := flag.String("config", "serial-gateway.yaml", "config file path")
	httpPort := flag.Int("http-port", 0, "override HTTP port (0 = use config)")
	flag.Parse()
	if err := runHost(func(ctx context.Context, ready func()) error {
		path, err := platformConfigPath(*configPath)
		if err != nil {
			return err
		}
		return runApplication(ctx, ready, path, *httpPort)
	}); err != nil {
		fmt.Fprintf(os.Stderr, "SerialGateway failed: %v\n", err)
		os.Exit(1)
	}
}

func runConsole(run func(context.Context, func()) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return run(ctx, func() {})
}

// CLI 与 SCM 共用启动、就绪和取消链路；HTTP 必须实际绑定后才报告就绪。
func runApplication(ctx context.Context, ready func(), path string, httpPort int) error {
	return runApplicationWithDiscovery(ctx, ready, path, httpPort, func(ctx context.Context, runtime *core.Runtime) {
		runtime.RunDiscovery(ctx)
	})
}

// 与发现循环解耦以便启动生命周期测试不枚举或打开真实 COM。
func runApplicationWithDiscovery(ctx context.Context, ready func(), path string, httpPort int, discover func(context.Context, *core.Runtime)) error {
	return runApplicationWithWorkers(ctx, ready, path, httpPort, discover, ensureLocalADB)
}

// 单次 ADB 检查与发现循环分别注入，测试不启动真实 ADB 或打开 COM。
func runApplicationWithWorkers(ctx context.Context, ready func(), path string, httpPort int, discover func(context.Context, *core.Runtime), ensureADB func(context.Context, *config.Config, *slog.Logger) error) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if httpPort != 0 {
		cfg.Gateway.HTTPPort = httpPort
	}
	logger, err := sgwlog.New(&cfg.Logging)
	if err != nil {
		return fmt.Errorf("initialize logger: %w", err)
	}
	slog.SetDefault(logger)

	listener, err := net.Listen("tcp", net.JoinHostPort(cfg.Gateway.Host, strconv.Itoa(cfg.Gateway.HTTPPort)))
	if err != nil {
		return fmt.Errorf("HTTP listen: %w", err)
	}
	defer listener.Close()
	pm := core.NewPortManager(cfg, logger)
	runtime := core.NewRuntime(cfg, pm, tunnel.NewManager(logger))
	workerCtx, cancelWorkers := context.WithCancel(ctx)
	var discoveryDone, adbDone chan struct{}
	defer func() {
		cancelWorkers()
		runtime.Shutdown()
		if discoveryDone != nil {
			<-discoveryDone
		}
		if adbDone != nil {
			<-adbDone
		}
	}()
	if err := pm.AutoStart(); err != nil {
		logger.Warn("auto-start had warnings", "error", err)
	}
	if err := runtime.StartTunnels(); err != nil {
		return fmt.Errorf("tunnel configuration: %w", err)
	}
	if needsLocalADB(cfg) {
		adbDone = make(chan struct{})
		go func() {
			defer close(adbDone)
			if err := ensureADB(workerCtx, cfg, logger); err != nil && workerCtx.Err() == nil {
				logger.Warn("local ADB startup failed", "error", err)
			}
		}()
	}
	discoveryDone = make(chan struct{})
	go func() {
		defer close(discoveryDone)
		discover(workerCtx, runtime)
	}()
	gw := sgwhttp.NewGatewayWithRuntime(runtime, pm, path, logger)
	server := &http.Server{
		Handler:     gw.Handler(),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	defer server.Close()
	logger.Info("SerialGateway started", "config", path, "http_port", cfg.Gateway.HTTPPort, "ssh_base_port", cfg.SSH.BasePort)
	ready()
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("HTTP serve: %w", err)
		}
		return nil
	case <-ctx.Done():
		logger.Info("shutting down...")
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			logger.Warn("HTTP graceful shutdown timed out", "error", err)
			_ = server.Close()
		}
		return nil
	}
}
