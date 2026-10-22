package main

import (
	"log/slog"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/tunnel"
)

// buildSerialSSHForwards 与运行期管理器复用端口派生规则。
func buildSerialSSHForwards(cfg *config.Config, logger *slog.Logger) []tunnel.ForwardSpec {
	return tunnel.BuildSerialSSHForwards(cfg, logger)
}
