package core

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/serial"
	"github.com/zisen123/serialgateway/internal/ssh"
	"github.com/zisen123/serialgateway/internal/tunnel"
)

// Additions 只包含允许增量加载的资源；省略的资源不会被删除。
type Additions struct {
	Ports            []config.PortConfig          `json:"ports"`
	ReverseTunnel    *config.ReverseTunnelConfig  `json:"reverse_tunnel,omitempty"`
	AdbReverseTunnel *config.ReverseTunnelConfig  `json:"adb_reverse_tunnel,omitempty"`
	SerialSSHTunnel  *config.ReverseTunnelConfig  `json:"serial_ssh_tunnel,omitempty"`
	ReverseTunnels   []config.ReverseTunnelConfig `json:"reverse_tunnels"`
}

type ReloadResult struct {
	PortsAdded   []string `json:"ports_added"`
	TunnelsAdded []string `json:"tunnels_added"`
	State        string   `json:"state"`
}

type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

// Runtime 串行协调配置快照和资源启动。已经启动的会话不被替换。
type Runtime struct {
	mu      sync.Mutex
	cfg     *config.Config
	pm      *PortManager
	tm      *tunnel.Manager
	stopped bool

	// 与配置事务共用 mu；仅显式添加成功才能解除本次运行的手动删除抑制。
	suppressed       map[string]bool
	listPorts        func() ([]serial.PortInfo, error)
	stopCh           chan struct{}
	stopOnce         sync.Once
	discoveryStarted bool // RunDiscovery 一次性生命周期，防止并发或取消后重复枚举。
}

func NewRuntime(cfg *config.Config, pm *PortManager, tm *tunnel.Manager) *Runtime {
	return &Runtime{
		cfg: config.Clone(cfg), pm: pm, tm: tm,
		suppressed: make(map[string]bool), listPorts: serial.ListPorts, stopCh: make(chan struct{}),
	}
}

func (rt *Runtime) Config() *config.Config {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return config.Clone(rt.cfg)
}

func (rt *Runtime) StartTunnels() error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.stopped {
		return fmt.Errorf("runtime is shutting down")
	}
	if err := validatePorts(rt.cfg); err != nil {
		return err
	}
	plan, err := rt.tm.Prepare(rt.cfg)
	if err != nil {
		return err
	}
	rt.tm.Commit(plan)
	return nil
}

func (rt *Runtime) Tunnels() []tunnel.Status {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.tm.Snapshot()
}

func (rt *Runtime) Apply(add Additions) (*ReloadResult, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	candidate, err := rt.merge(add)
	if err != nil {
		return nil, err
	}
	result, err := rt.apply(candidate)
	if err == nil {
		rt.unsuppress(add.Ports)
	}
	return result, err
}

// ApplyConfig 保留 PUT 的全量 JSON 入口，但拒绝不能无损热更新的全局字段。
func (rt *Runtime) ApplyConfig(cfg *config.Config) (*ReloadResult, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	cfg = config.Clone(cfg)
	config.ApplyDefaults(cfg)
	oldGlobals, newGlobals := config.Clone(rt.cfg), config.Clone(cfg)
	clearResources(oldGlobals)
	clearResources(newGlobals)
	if !reflect.DeepEqual(oldGlobals, newGlobals) {
		return nil, invalid("global configuration changes require a restart; use POST /api/reload to add resources")
	}
	candidate, err := rt.merge(Resources(cfg))
	if err != nil {
		return nil, err
	}
	result, err := rt.apply(candidate)
	if err == nil {
		rt.unsuppress(cfg.Ports)
	}
	return result, err
}

// 调用者持有 rt.mu，失败的显式请求不得解除自动发现抑制。
func (rt *Runtime) unsuppress(ports []config.PortConfig) {
	for _, p := range ports {
		delete(rt.suppressed, p.Device)
	}
}

func clearResources(cfg *config.Config) {
	cfg.Ports = nil
	cfg.ReverseTunnels = nil
	cfg.ReverseTunnel = config.ReverseTunnelConfig{}
	cfg.AdbReverseTunnel = config.ReverseTunnelConfig{}
	cfg.SerialSSHTunnel = config.ReverseTunnelConfig{}
}

func Resources(cfg *config.Config) Additions {
	return Additions{
		Ports: cfg.Ports, ReverseTunnels: cfg.ReverseTunnels,
		ReverseTunnel: &cfg.ReverseTunnel, AdbReverseTunnel: &cfg.AdbReverseTunnel,
		SerialSSHTunnel: &cfg.SerialSSHTunnel,
	}
}

func invalid(format string, args ...interface{}) error {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}

func (rt *Runtime) merge(add Additions) (*config.Config, error) {
	candidate := config.Clone(rt.cfg)
	seen := make(map[string]bool)
	for _, p := range add.Ports {
		if seen[p.Device] {
			return nil, invalid("duplicate device %s", p.Device)
		}
		seen[p.Device] = true
		if p.Baudrate == 0 {
			p.Baudrate = candidate.SerialDefaults.Baudrate
		}
		found := false
		for _, old := range candidate.Ports {
			if old.Device != p.Device {
				continue
			}
			baudrate := old.Baudrate
			if baudrate == 0 {
				baudrate = candidate.SerialDefaults.Baudrate
			}
			if baudrate != p.Baudrate {
				return nil, invalid("cannot change baudrate of existing port %s without a restart", p.Device)
			}
			found = true
		}
		if !found {
			candidate.Ports = append(candidate.Ports, p)
		}
	}
	for _, pair := range []struct {
		dst *config.ReverseTunnelConfig
		src *config.ReverseTunnelConfig
	}{
		{&candidate.ReverseTunnel, add.ReverseTunnel},
		{&candidate.AdbReverseTunnel, add.AdbReverseTunnel},
		{&candidate.SerialSSHTunnel, add.SerialSSHTunnel},
	} {
		if pair.src != nil && pair.src.Host != "" {
			*pair.dst = *pair.src
		}
	}
	seen = make(map[string]bool)
	for i, t := range add.ReverseTunnels {
		if t.Host == "" {
			continue
		}
		name := t.Name
		if name == "" {
			// 旧 YAML 的无名条目只允许在原位置复用，新增条目必须命名。
			if i >= len(rt.cfg.ReverseTunnels) || rt.cfg.ReverseTunnels[i].Name != "" {
				return nil, invalid("new reverse_tunnels entries require a name")
			}
			name = fmt.Sprintf("reverse_tunnels[%d]", i)
		}
		if seen[name] {
			return nil, invalid("duplicate tunnel name %s", name)
		}
		seen[name] = true
		found := false
		for j, old := range candidate.ReverseTunnels {
			oldName := old.Name
			if oldName == "" {
				oldName = fmt.Sprintf("reverse_tunnels[%d]", j)
			}
			if oldName == name {
				if old.Name == "" && t.Name == oldName {
					// 按位置名称显式重添旧项时，仍保留无名 YAML 的兼容标识。
					t.Name = ""
				}
				candidate.ReverseTunnels[j] = t
				found = true
				break
			}
		}
		if !found {
			if strings.HasPrefix(name, "reverse_tunnels[") {
				return nil, invalid("tunnel name %s is reserved for legacy unnamed entries", name)
			}
			candidate.ReverseTunnels = append(candidate.ReverseTunnels, t)
		}
	}
	config.ApplyDefaults(candidate)
	return candidate, nil
}

func validSerialDevice(device string) bool {
	num, err := strconv.Atoi(strings.TrimPrefix(device, "COM"))
	return err == nil && num > 0 && device == fmt.Sprintf("COM%d", num)
}

func validatePorts(cfg *config.Config) error {
	seen := make(map[int]string)
	for _, p := range cfg.Ports {
		if !validSerialDevice(p.Device) {
			return invalid("invalid serial device %q: expected COM followed by a positive integer", p.Device)
		}
		port := ssh.PortMapping(p.Device, cfg)
		if port < 1 || port > 65535 || port == cfg.Gateway.HTTPPort {
			return invalid("invalid or conflicting SSH port for %s", p.Device)
		}
		if old, ok := seen[port]; ok {
			return invalid("duplicate SSH port for %s and %s", old, p.Device)
		}
		seen[port] = p.Device
		if p.Baudrate < 0 {
			return invalid("invalid baudrate for %s", p.Device)
		}
	}
	return nil
}

func (rt *Runtime) apply(candidate *config.Config) (*ReloadResult, error) {
	return rt.applyPorts(candidate, candidate.Ports)
}

// applyPorts 复用完整资源校验与提交，但只启动本事务指定的串口。
// 自动发现每设备独立事务，不能重试其他配置串口并被其失败阻挡。
func (rt *Runtime) applyPorts(candidate *config.Config, ports []config.PortConfig) (*ReloadResult, error) {
	if rt.stopped {
		return nil, fmt.Errorf("runtime is shutting down")
	}
	if err := validatePorts(candidate); err != nil {
		return nil, err
	}
	plan, err := rt.tm.Prepare(candidate)
	if err != nil {
		return nil, invalid("invalid tunnels: %v", err)
	}
	added := make([]string, 0)
	for _, p := range ports {
		if rt.pm.GetServer(p.Device) != nil {
			continue
		}
		if _, err := rt.pm.AddConfiguredPort(p, candidate); err != nil {
			// 只回滚本次创建的串口，不触碰原有资源；隧道尚未启动。
			for _, device := range added {
				rt.pm.RemoveMapping(device)
			}
			return nil, fmt.Errorf("start %s: %w", p.Device, err)
		}
		added = append(added, p.Device)
	}
	tunnels := rt.tm.Commit(plan)
	rt.cfg = candidate
	rt.pm.UpdateConfig(candidate)
	return &ReloadResult{PortsAdded: added, TunnelsAdded: tunnels, State: "accepted"}, nil
}

// AddMapping 保留临时映射不自动录制的语义，同时同步串口隧道。
func (rt *Runtime) AddMapping(device string) (*ssh.SSHServer, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.stopped {
		return nil, fmt.Errorf("runtime is shutting down")
	}
	if rt.pm.GetServer(device) != nil {
		return nil, fmt.Errorf("mapping already exists for %s", device)
	}
	portCfg := config.PortConfig{Device: device}
	for _, p := range rt.cfg.Ports {
		if p.Device == device {
			portCfg = p
			break
		}
	}
	candidate, err := rt.merge(Additions{Ports: []config.PortConfig{portCfg}})
	if err != nil {
		return nil, err
	}
	if err := validatePorts(candidate); err != nil {
		return nil, err
	}
	plan, err := rt.tm.Prepare(candidate)
	if err != nil {
		return nil, invalid("invalid tunnels: %v", err)
	}
	srv, err := rt.pm.AddMapping(device)
	if err != nil {
		return nil, err
	}
	rt.tm.Commit(plan)
	rt.cfg = candidate
	rt.pm.UpdateConfig(candidate)
	delete(rt.suppressed, device)
	return srv, nil
}

// RemoveMapping 删除运行时串口及其所有自动派生转发，不改写启动 YAML。
func (rt *Runtime) RemoveMapping(device string) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.stopped {
		return tunnel.ErrStopped
	}
	found := rt.pm.GetServer(device) != nil
	candidate := config.Clone(rt.cfg)
	ports := make([]config.PortConfig, 0, len(candidate.Ports))
	for _, p := range candidate.Ports {
		if p.Device == device {
			found = true
			continue
		}
		ports = append(ports, p)
	}
	if !found {
		return fmt.Errorf("no mapping for %s: %w", device, ErrMappingNotFound)
	}
	// 先抑制再撤销转发：多个中转部分成功或停止出错时也不得被扫描复活。
	rt.suppressed[device] = true
	port := ssh.PortMapping(device, rt.cfg)
	if err := rt.tm.RemoveSerialPort(device, port); err != nil {
		return err
	}
	var err error
	if rt.pm.GetServer(device) != nil {
		err = rt.pm.RemoveMapping(device)
	}
	// 服务停止错误也不能把已移除的映射留在内存配置中，导致下次自动复活。
	candidate.Ports = ports
	rt.cfg = candidate
	rt.pm.UpdateConfig(candidate)
	return err
}

// RemoveTunnel 停止指定隧道并移除内存配置，启动 YAML 保持不变。
func (rt *Runtime) RemoveTunnel(name string) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.stopped {
		return tunnel.ErrStopped
	}
	if err := rt.tm.Remove(name); err != nil {
		return err
	}
	candidate := config.Clone(rt.cfg)
	switch name {
	case "reverse_tunnel":
		candidate.ReverseTunnel = config.ReverseTunnelConfig{}
	case "adb_reverse_tunnel":
		candidate.AdbReverseTunnel = config.ReverseTunnelConfig{}
	case "serial_ssh_tunnel":
		candidate.SerialSSHTunnel = config.ReverseTunnelConfig{}
	default:
		for i, entry := range candidate.ReverseTunnels {
			entryName := entry.Name
			if entryName == "" {
				entryName = fmt.Sprintf("reverse_tunnels[%d]", i)
			}
			if entryName == name {
				// 保留位置与名称，避免删除旧无名项后其它位置标识发生变化。
				candidate.ReverseTunnels[i] = config.ReverseTunnelConfig{Name: entry.Name}
				break
			}
		}
	}
	rt.cfg = candidate
	rt.pm.UpdateConfig(candidate)
	return nil
}

func (rt *Runtime) Shutdown() {
	// 不依赖调用者取消 context；枚举尚未返回也必须停止发现且丢弃结果。
	rt.stopOnce.Do(func() { close(rt.stopCh) })
	// 先取消网络任务，允许打断持有运行期事务锁、等待远端撤销应答的删除请求。
	rt.tm.Stop()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.stopped {
		return
	}
	rt.stopped = true
	rt.tm.Stop()
	rt.pm.Shutdown()
}
