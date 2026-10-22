package core

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/recorder"
	"github.com/zisen123/serialgateway/internal/ssh"
)

// ErrMappingNotFound 表示指定串口映射不存在，支持 errors.Is 判断。
var ErrMappingNotFound = errors.New("mapping not found")

type PortManager struct {
	cfg       *config.Config
	logger    *slog.Logger
	servers   map[string]*ssh.SSHServer
	recorders map[string]*recorder.FileRecorder
	mu        sync.RWMutex
}

func NewPortManager(cfg *config.Config, logger *slog.Logger) *PortManager {
	return &PortManager{
		cfg:       config.Clone(cfg),
		logger:    logger,
		servers:   make(map[string]*ssh.SSHServer),
		recorders: make(map[string]*recorder.FileRecorder),
	}
}

// UpdateConfig 更新后续普通映射及自动启动使用的不可变快照，不改变现有服务。
func (pm *PortManager) UpdateConfig(cfg *config.Config) {
	snapshot := config.Clone(cfg)
	pm.mu.Lock()
	pm.cfg = snapshot
	pm.mu.Unlock()
}

func (pm *PortManager) AutoStart() error {
	pm.mu.RLock()
	cfg := pm.cfg
	pm.mu.RUnlock()
	for _, portCfg := range cfg.Ports {
		if _, err := pm.addConfiguredPort(portCfg, cfg, true); err != nil {
			pm.logger.Error("configured mapping start failed", "device", portCfg.Device, "error", err)
		}
	}
	return nil
}

func (pm *PortManager) Mappings() []map[string]interface{} {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	result := make([]map[string]interface{}, 0, len(pm.servers))
	for _, srv := range pm.servers {
		status := "inactive"
		if srv.IsRunning() {
			status = "active"
		}
		result = append(result, map[string]interface{}{
			"serial_port": srv.Device(),
			"ssh_port":    srv.Port(),
			"baudrate":    srv.Session().Baudrate(),
			"connected":   srv.Session().IsConnected(),
			"status":      status,
			"connections": 0,
		})
	}
	return result
}

func (pm *PortManager) GetServer(device string) *ssh.SSHServer {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.servers[device]
}

func (pm *PortManager) AddMapping(device string) (*ssh.SSHServer, error) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.addMappingLocked(device, pm.cfg, false)
}

// AddConfiguredPort 按启动规则创建映射和录制器；cfg 应已包含 port 的波特率。
// 传入配置只读，失败时不发布映射，也不更新后续普通映射使用的配置。
func (pm *PortManager) AddConfiguredPort(port config.PortConfig, cfg *config.Config) (*ssh.SSHServer, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is required for %s", port.Device)
	}
	return pm.addConfiguredPort(port, config.Clone(cfg), false)
}

func (pm *PortManager) addConfiguredPort(port config.PortConfig, cfg *config.Config, skipExisting bool) (*ssh.SSHServer, error) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if srv, exists := pm.servers[port.Device]; exists && skipExisting {
		return srv, nil
	}
	return pm.addMappingLocked(port.Device, cfg, true)
}

// addMappingLocked 在服务及可选录制器都启动成功后，一次性发布映射。
func (pm *PortManager) addMappingLocked(device string, cfg *config.Config, record bool) (*ssh.SSHServer, error) {
	if _, exists := pm.servers[device]; exists {
		return nil, fmt.Errorf("mapping already exists for %s", device)
	}
	srv, err := ssh.NewSSHServer(device, cfg, pm.logger.With("device", device))
	if err != nil {
		return nil, err
	}
	var rec *recorder.FileRecorder
	if record {
		rec, err = recorder.NewFileRecorder(
			device,
			cfg.FileRecording.OutputDir,
			cfg.FileRecording.MaxSizeMB,
			cfg.FileRecording.TrimSizeMB,
			pm.logger.With("component", "recorder", "device", device),
		)
		if err != nil {
			_ = srv.Stop()
			return nil, fmt.Errorf("create recorder for %s: %w", device, err)
		}
		// 开始监听前附加录制器，避免客户端提前打开串口后与读取循环竞态。
		srv.Session().SetRecorder(rec)
	}
	if err := srv.Start(); err != nil {
		_ = srv.Stop()
		if rec != nil {
			rec.Stop()
		}
		return nil, err
	}
	if rec != nil {
		pm.recorders[device] = rec
		pm.logger.Info("file recorder started", "device", device, "dir", cfg.FileRecording.OutputDir)
	}
	pm.servers[device] = srv
	pm.logger.Info("started mapping", "device", device, "ssh_port", srv.Port())
	return srv, nil
}

func (pm *PortManager) RemoveMapping(device string) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	srv, exists := pm.servers[device]
	if !exists {
		return fmt.Errorf("%w: %s", ErrMappingNotFound, device)
	}
	err := srv.Stop()
	if rec, exists := pm.recorders[device]; exists {
		rec.Stop()
		delete(pm.recorders, device)
	}
	delete(pm.servers, device)
	return err
}

func (pm *PortManager) Shutdown() {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	for _, srv := range pm.servers {
		_ = srv.Stop()
	}
	pm.servers = make(map[string]*ssh.SSHServer)
	for _, rec := range pm.recorders {
		rec.Stop()
	}
	pm.recorders = make(map[string]*recorder.FileRecorder)
}
