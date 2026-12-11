package http

import (
	"log/slog"
	"net"
	"net/http"
	"strconv"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/core"
	"github.com/zisen123/serialgateway/internal/tunnel"
)

type Gateway struct {
	pm         *core.PortManager
	runtime    *core.Runtime
	configPath string
	logger     *slog.Logger
}

func NewGatewayWithManager(cfg *config.Config, pm *core.PortManager, logger *slog.Logger) *Gateway {
	return NewGatewayWithRuntime(core.NewRuntime(cfg, pm, tunnel.NewManager(logger)), pm, "", logger)
}

func NewGatewayWithRuntime(runtime *core.Runtime, pm *core.PortManager, configPath string, logger *slog.Logger) *Gateway {
	return &Gateway{pm: pm, runtime: runtime, configPath: configPath, logger: logger}
}

func (gw *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/ports", gw.handleGetPorts)
	mux.HandleFunc("/api/mappings", gw.handleMappings)
	mux.HandleFunc("/api/mappings/", gw.handleMappingDetail)
	mux.HandleFunc("/api/config", gw.handleConfig)
	mux.HandleFunc("/api/reload", gw.handleReload)
	mux.HandleFunc("/api/tunnels", gw.handleTunnels)
	mux.HandleFunc("/api/tunnels/", gw.handleTunnelDetail)
	return mux
}

func (gw *Gateway) StartHTTP() {
	addr := net.JoinHostPort(gw.runtime.Config().Gateway.Host, strconv.Itoa(gw.runtime.Config().Gateway.HTTPPort))
	gw.logger.Info("HTTP API listening", "addr", addr)
	if err := http.ListenAndServe(addr, gw.Handler()); err != nil {
		gw.logger.Error("HTTP API stopped", "error", err)
	}
}
