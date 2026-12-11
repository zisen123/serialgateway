package tunnel

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/zisen123/serialgateway/internal/config"
	gatewayssh "github.com/zisen123/serialgateway/internal/ssh"
	gossh "golang.org/x/crypto/ssh"
)

var (
	// ErrNotFound 表示逻辑隧道不存在或已进入删除流程，可通过 errors.Is 判断。
	ErrNotFound = errors.New("tunnel not found")
	// ErrStopped 表示管理器已经停止，不再接受新增或删除操作。
	ErrStopped = errors.New("tunnel manager is stopped")
)

// Status 表示已接受的逻辑隧道，并不证明 SSH 已连接；不包含认证字段。
type Status struct {
	Name             string        `json:"name"`
	Kind             string        `json:"kind"`
	Host             string        `json:"host"`
	Port             int           `json:"port"`
	BindAddress      string        `json:"bind_address"`
	LocalPort        int           `json:"local_port,omitempty"`
	RemotePortPolicy string        `json:"remote_port_policy"`
	State            string        `json:"state"`
	Forwards         []ForwardSpec `json:"forwards"`
}

type tunnelSpec struct {
	cfg      config.ReverseTunnelConfig
	sshCfg   config.SSHConfig
	basePort int
	forwards []ForwardSpec
}

// ForwardRemover 只撤销指定远端监听，不停止共享 SSH 上的其他转发。
type ForwardRemover interface {
	RemoveForward(remotePort int) error
}

type managedChild struct {
	Tunnel
	forwards []ForwardSpec // 仅由 Manager.mu 保护，记录本子连接拥有的转发。
	stopOnce sync.Once
}

func (c *managedChild) stop() { c.stopOnce.Do(c.Tunnel.Stop) }

type managedTunnel struct {
	spec           tunnelSpec
	children       []*managedChild
	deleting       bool
	serialRemoving bool
	serialFailed   map[int]bool // 局部撤销失败后禁止 Prepare 把已成功删除的规则重新加回。
	stopOnce       sync.Once
}

// stop 由 Remove 和管理器 Stop 共用，确保每个子隧道只停止一次；
// 调用前须在登记锁下禁止继续追加 children，等待时不占用登记锁。
func (t *managedTunnel) stop() {
	t.stopOnce.Do(func() {
		var wg sync.WaitGroup
		for _, child := range t.children {
			wg.Add(1)
			go func() {
				defer wg.Done()
				child.stop()
			}()
		}
		wg.Wait()
	})
}

type plannedTunnel struct {
	spec  tunnelSpec
	delta []ForwardSpec
	child Tunnel
}

// Plan 保存已校验但尚未启动的新增项。Runtime 必须把 Prepare/Commit
// 与端口和配置变更放在同一个串行事务内。
type Plan struct {
	manager    *Manager
	generation uint64
	additions  []plannedTunnel
	committed  bool
}

type tunnelFactory func(tunnelSpec, []ForwardSpec) (Tunnel, error)

// Manager 支持增量添加和按名称删除，拒绝修改已有有效配置。
// serial_ssh 的增量使用独立子隧道，保留原有 SSH 连接。
type Manager struct {
	mu         sync.RWMutex
	serialMu   sync.Mutex // 串行局部删除；网络清理期间不占登记锁。
	logger     *slog.Logger
	entries    map[string]*managedTunnel
	factory    tunnelFactory
	generation uint64
	stopped    bool
	stopOnce   sync.Once
}

func NewManager(logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	m := &Manager{logger: logger, entries: make(map[string]*managedTunnel)}
	m.factory = func(spec tunnelSpec, forwards []ForwardSpec) (Tunnel, error) {
		cfg, sshCfg := spec.cfg, spec.sshCfg
		logger := m.logger.With("name", cfg.Name)
		if cfg.Kind == "local_forward" {
			return NewLocalForward(&cfg, logger), nil
		}
		var child *ReverseTunnel
		if cfg.Kind == "serial_ssh" {
			child = NewMulti(&cfg, &sshCfg, forwards, logger)
		} else {
			child = New(&cfg, &sshCfg, logger)
		}
		// 热创建不得杀掉占用远端端口的其他服务。
		child.disableRemoteCleanup = true
		return child, nil
	}
	return m
}

func (m *Manager) Prepare(input *config.Config) (*Plan, error) {
	if input == nil {
		return nil, fmt.Errorf("nil tunnel configuration")
	}
	// 深拷贝后应用默认值，不改变调用者持有的配置。
	cfg := config.Clone(input)
	config.ApplyDefaults(cfg)
	specs, err := collectTunnelSpecs(cfg)
	if err != nil {
		return nil, err
	}

	// 同时串行构建计划，使 factory 无需自行协调并发 Prepare。
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return nil, ErrStopped
	}
	plan := &Plan{manager: m, generation: m.generation}
	// 调用者遗漏旧项也不能删除监听；冲突检查仍包含所有已登记端口。
	combined := make(map[string]tunnelSpec, len(m.entries)+len(specs))
	for name, existing := range m.entries {
		combined[name] = existing.spec
	}
	for _, spec := range specs {
		name := spec.cfg.Name
		old, exists := m.entries[name]
		var delta []ForwardSpec
		if exists {
			// 删除完成前保留名称及全部监听预留，禁止追加 delta 或重添同名。
			if old.deleting || old.serialRemoving || len(old.serialFailed) != 0 {
				return nil, fmt.Errorf("tunnel %q: deletion is in progress", name)
			}
			if !sameTunnelConfig(old.spec, spec) {
				return nil, fmt.Errorf("tunnel %q: changing existing configuration is not supported", name)
			}
			if spec.cfg.Kind != "serial_ssh" {
				continue
			}
			seen := make(map[int]ForwardSpec, len(old.spec.forwards))
			for _, f := range old.spec.forwards {
				seen[f.RemotePort] = f
			}
			for _, f := range spec.forwards {
				if previous, found := seen[f.RemotePort]; found {
					if previous != f {
						return nil, fmt.Errorf("tunnel %q: changing existing forward is not supported", name)
					}
					continue
				}
				delta = append(delta, f)
			}
			if len(delta) == 0 {
				continue
			}
			spec.forwards = append(append([]ForwardSpec(nil), old.spec.forwards...), delta...)
		} else {
			delta = append([]ForwardSpec(nil), spec.forwards...)
		}
		combined[name] = spec
		plan.additions = append(plan.additions, plannedTunnel{spec: spec, delta: delta})
	}
	if err := validateListenerConflicts(combined, cfg); err != nil {
		return nil, err
	}
	// 全部校验通过后才构建；后续项失败也不会提前启动任何子隧道。
	for i := range plan.additions {
		addition := &plan.additions[i]
		if addition.spec.cfg.Kind == "serial_ssh" && len(addition.delta) == 0 {
			continue
		}
		child, err := m.factory(addition.spec, addition.delta)
		if err != nil {
			return nil, fmt.Errorf("tunnel %q: construct: %w", addition.spec.cfg.Name, err)
		}
		if child == nil {
			return nil, fmt.Errorf("tunnel %q: factory returned no tunnel", addition.spec.cfg.Name)
		}
		addition.child = child
	}
	return plan, nil
}

// Commit 接受后台连接尝试，不承诺 SSH 已连接。忽略过期、外部或已提交计划；
// 调用者串行保护事务时，正常计划不会过期。
func (m *Manager) Commit(plan *Plan) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := []string{}
	if plan == nil || plan.manager != m || plan.committed || plan.generation != m.generation || m.stopped {
		return names
	}
	for _, addition := range plan.additions {
		name := addition.spec.cfg.Name
		entry := m.entries[name]
		if entry == nil {
			entry = &managedTunnel{}
			m.entries[name] = entry
		}
		entry.spec = addition.spec
		if addition.child != nil {
			addition.child.Start()
			entry.children = append(entry.children, &managedChild{Tunnel: addition.child, forwards: append([]ForwardSpec(nil), addition.delta...)})
		}
		m.logger.Info("tunnel accepted", "name", name, "kind", addition.spec.cfg.Kind, "forwards", len(addition.spec.forwards), "delta_forwards", len(addition.delta), "state", "accepted")
		names = append(names, name)
	}
	plan.committed = true
	m.generation++
	return names
}

func (m *Manager) Snapshot() []Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]Status, 0, len(m.entries))
	state := "accepted"
	if m.stopped {
		state = "stopped"
	}
	for name, entry := range m.entries {
		cfg := entry.spec.cfg
		forwards := append([]ForwardSpec{}, entry.spec.forwards...)
		entryState := state
		if entry.deleting && !m.stopped {
			entryState = "deleting"
		} else if len(entry.serialFailed) != 0 && !m.stopped {
			entryState = "remove_failed"
		}
		result = append(result, Status{Name: name, Kind: cfg.Kind, Host: cfg.Host, Port: cfg.Port, BindAddress: cfg.BindAddress, LocalPort: cfg.LocalPort, RemotePortPolicy: cfg.RemotePortPolicy, State: entryState, Forwards: forwards})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

// Remove 删除整个逻辑隧道（包括所有 serial_ssh 增量子隧道）。
// 删除开始即淘汰已准备的计划，停止完成后才释放名称与监听预留。
// 与 Stop 并发时，先开始的 Remove 仍等待清理并返回成功；
// Stop 开始后的调用返回 ErrStopped，不存在或已在删除的名称返回 ErrNotFound。
func (m *Manager) Remove(name string) error {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return ErrStopped
	}
	entry, exists := m.entries[name]
	if !exists || entry.deleting {
		m.mu.Unlock()
		return fmt.Errorf("tunnel %q: %w", name, ErrNotFound)
	}
	entry.deleting = true
	m.generation++
	m.mu.Unlock()

	// 清理时保留 entry，Snapshot 可读取，其他隧道仍可准备和提交。
	entry.stop()

	m.mu.Lock()
	delete(m.entries, name)
	// 删除期间准备的计划也不应跨越释放预留的边界提交。
	m.generation++
	m.mu.Unlock()
	m.logger.Info("tunnel removed", "name", name)
	return nil
}

// RemoveSerialPort 从全部串口逻辑隧道撤销一个串口，保留连接配置和空逻辑项。
// 删除期间保留旧监听预留，网络清理不占登记锁；Stop 可以随时取消清理。
// 已无对应转发时幂等成功，开始前已停止则返回 ErrStopped。
func (m *Manager) RemoveSerialPort(device string, port int) error {
	m.serialMu.Lock()
	defer m.serialMu.Unlock()
	type removal struct {
		entry    *managedTunnel
		child    *managedChild
		remover  ForwardRemover
		retained []ForwardSpec
		err      error
	}
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return ErrStopped
	}
	var entries []*managedTunnel
	var removals []removal
	for _, entry := range m.entries {
		if entry.spec.cfg.Kind != "serial_ssh" || entry.deleting {
			continue
		}
		if len(withoutSerialForward(entry.spec.forwards, device, port)) == len(entry.spec.forwards) && !entry.serialFailed[port] {
			continue
		}
		entries = append(entries, entry)
		for _, child := range entry.children {
			retained := withoutSerialForward(child.forwards, device, port)
			if len(retained) == len(child.forwards) {
				continue
			}
			remover, ok := child.Tunnel.(ForwardRemover)
			if !ok {
				m.mu.Unlock()
				return fmt.Errorf("serial tunnel %q: child cannot remove a forward", entry.spec.cfg.Name)
			}
			removals = append(removals, removal{entry: entry, child: child, remover: remover, retained: retained})
		}
	}
	if len(entries) == 0 {
		m.mu.Unlock()
		return nil
	}
	for _, entry := range entries {
		entry.serialRemoving = true
	}
	m.generation++
	m.mu.Unlock()

	// 各逻辑项同时清理，避免某个中转服务器阻塞其他项收到撤销命令。
	var wg sync.WaitGroup
	for i := range removals {
		item := &removals[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := item.remover.RemoveForward(port); err != nil {
				item.err = fmt.Errorf("serial tunnel %q: remove forward %d: %w", item.entry.spec.cfg.Name, port, err)
				return
			}
			if len(item.retained) == 0 {
				item.child.stop()
			}
		}()
	}
	wg.Wait()
	var result error
	failed := make(map[*managedTunnel]bool)
	m.mu.Lock()
	for _, item := range removals {
		if item.err != nil {
			failed[item.entry] = true
			result = errors.Join(result, item.err)
		} else {
			item.child.forwards = item.retained
		}
	}
	// 跨多个中转服务器部分成功时必须登记实际结果，失败项继续保留预留可重试。
	for _, entry := range entries {
		if !failed[entry] {
			entry.spec.forwards = withoutSerialForward(entry.spec.forwards, device, port)
		}
	}
	for _, entry := range entries {
		entry.serialRemoving = false
		if result != nil {
			if entry.serialFailed == nil {
				entry.serialFailed = make(map[int]bool)
			}
			entry.serialFailed[port] = true
		} else {
			delete(entry.serialFailed, port)
		}
	}
	m.generation++
	m.mu.Unlock()
	return result
}

// 始终分配新集合，不能原地修改准备计划或活动连接仍引用的底层数组。
func withoutSerialForward(forwards []ForwardSpec, device string, port int) []ForwardSpec {
	retained := make([]ForwardSpec, 0, len(forwards))
	for _, forward := range forwards {
		if forward.Label != device || forward.RemotePort != port {
			retained = append(retained, forward)
		}
	}
	return retained
}

func (m *Manager) Stop() {
	m.stopOnce.Do(func() {
		m.mu.Lock()
		m.stopped = true
		m.generation++
		entries := make([]*managedTunnel, 0, len(m.entries))
		for _, entry := range m.entries {
			// 包括仍在删除的 entry，与 Remove 共用且等待同一次清理。
			entries = append(entries, entry)
		}
		m.mu.Unlock()
		// 所有逻辑隧道并行停止，避免慢清理延迟其他隧道收到停止信号。
		var wg sync.WaitGroup
		for _, entry := range entries {
			wg.Add(1)
			go func() {
				defer wg.Done()
				entry.stop()
			}()
		}
		wg.Wait()
	})
}

func sameTunnelConfig(a, b tunnelSpec) bool {
	return a.cfg == b.cfg && a.basePort == b.basePort && reflect.DeepEqual(a.sshCfg, b.sshCfg)
}

func collectTunnelSpecs(cfg *config.Config) ([]tunnelSpec, error) {
	legacy := []struct {
		name string
		cfg  config.ReverseTunnelConfig
	}{
		{"reverse_tunnel", cfg.ReverseTunnel}, {"adb_reverse_tunnel", cfg.AdbReverseTunnel}, {"serial_ssh_tunnel", cfg.SerialSSHTunnel},
	}
	result := []tunnelSpec{}
	seen := map[string]bool{}
	add := func(name string, candidate config.ReverseTunnelConfig) error {
		if candidate.Host == "" {
			return nil
		}
		if seen[name] {
			return fmt.Errorf("duplicate tunnel name %q", name)
		}
		seen[name] = true
		candidate.Name = name
		spec, err := normalizeTunnelSpec(candidate, cfg)
		if err != nil {
			return fmt.Errorf("tunnel %q: %w", name, err)
		}
		result = append(result, spec)
		return nil
	}
	for _, candidate := range legacy {
		if candidate.name == "serial_ssh_tunnel" {
			candidate.cfg.Kind = "serial_ssh"
		}
		if err := add(candidate.name, candidate.cfg); err != nil {
			return nil, err
		}
	}
	for i, candidate := range cfg.ReverseTunnels {
		name := candidate.Name
		if name == "" {
			name = fmt.Sprintf("reverse_tunnels[%d]", i)
		}
		if name == "reverse_tunnel" || name == "adb_reverse_tunnel" || name == "serial_ssh_tunnel" {
			return nil, fmt.Errorf("reserved tunnel name %q", name)
		}
		if strings.TrimSpace(name) != name || name == "" {
			return nil, fmt.Errorf("invalid tunnel name")
		}
		if err := add(name, candidate); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func normalizeTunnelSpec(candidate config.ReverseTunnelConfig, cfg *config.Config) (tunnelSpec, error) {
	if candidate.Kind == "" {
		candidate.Kind = "tcp"
	}
	switch candidate.Kind {
	case "tcp", "serial_ssh", "local_forward":
	default:
		return tunnelSpec{}, fmt.Errorf("unsupported kind %q", candidate.Kind)
	}
	if err := validHost(candidate.Host); err != nil {
		return tunnelSpec{}, fmt.Errorf("invalid host")
	}
	candidate.Host = canonicalHost(candidate.Host)
	if err := validPort(candidate.Port); err != nil {
		return tunnelSpec{}, fmt.Errorf("invalid SSH port")
	}
	if strings.TrimSpace(candidate.User) == "" {
		return tunnelSpec{}, fmt.Errorf("user is required")
	}
	if candidate.Password == "" && candidate.PrivateKeyFile == "" {
		return tunnelSpec{}, fmt.Errorf("password or private_key_file is required")
	}
	if candidate.PrivateKeyFile != "" {
		if _, err := loadPrivateKey(candidate.PrivateKeyFile); err != nil {
			return tunnelSpec{}, fmt.Errorf("private_key_file must be readable and contain a valid private key")
		}
	}
	if err := validHost(candidate.BindAddress); err != nil {
		return tunnelSpec{}, fmt.Errorf("invalid bind_address")
	}
	candidate.BindAddress = canonicalHost(candidate.BindAddress)
	spec := tunnelSpec{}
	if candidate.Kind == "serial_ssh" {
		// 兼容旧串口隧道：忽略全部单端口转发和代理字段。
		candidate.RemotePort, candidate.LocalPort = 0, 0
		candidate.TargetHost, candidate.Mode = "", "tcp"
		candidate.TargetUser, candidate.TargetPassword, candidate.TargetPrivateKey = "", "", ""
		spec.basePort = cfg.SSH.BasePort
		spec.forwards = BuildSerialSSHForwards(cfg, slog.Default())
	} else {
		if candidate.Mode == "" {
			candidate.Mode = "tcp"
		}
		if candidate.Mode != "tcp" && candidate.Mode != "ssh_proxy" {
			return tunnelSpec{}, fmt.Errorf("unsupported mode %q", candidate.Mode)
		}
		if candidate.Kind == "local_forward" && candidate.Mode != "tcp" {
			return tunnelSpec{}, fmt.Errorf("local_forward only supports tcp mode")
		}
		if validPort(candidate.RemotePort) != nil || validPort(candidate.LocalPort) != nil {
			return tunnelSpec{}, fmt.Errorf("local_port and remote_port must be in 1..65535")
		}
		if err := validHost(candidate.TargetHost); err != nil {
			return tunnelSpec{}, fmt.Errorf("invalid target_host")
		}
		candidate.TargetHost = canonicalHost(candidate.TargetHost)
		if candidate.Mode == "ssh_proxy" {
			if cfg.SSH.Auth.Type != "password" {
				return tunnelSpec{}, fmt.Errorf("ssh_proxy requires gateway ssh.auth.type=password")
			}
			if strings.TrimSpace(candidate.TargetUser) == "" {
				return tunnelSpec{}, fmt.Errorf("ssh_proxy requires target_user")
			}
			if candidate.TargetPrivateKey != "" {
				if _, err := loadPrivateKey(candidate.TargetPrivateKey); err != nil {
					return tunnelSpec{}, fmt.Errorf("target_private_key_file must be readable and contain a valid private key")
				}
			}
			// 缺失主机密钥仍按旧行为延迟生成；已有密钥必须可用。
			// Prepare 不写文件，也不会连接网络。
			key, err := os.ReadFile("host_key")
			if err != nil && !os.IsNotExist(err) {
				return tunnelSpec{}, fmt.Errorf("gateway host_key must be readable")
			}
			if err == nil {
				if _, err := gossh.ParsePrivateKey(key); err != nil {
					return tunnelSpec{}, fmt.Errorf("gateway host_key must contain a valid private key")
				}
			}
			spec.sshCfg.Auth = config.SSHAuth{Type: cfg.SSH.Auth.Type, Password: cfg.SSH.Auth.Password}
		} else {
			candidate.TargetUser, candidate.TargetPassword, candidate.TargetPrivateKey = "", "", ""
		}
		spec.forwards = []ForwardSpec{{RemotePort: candidate.RemotePort, TargetHost: candidate.TargetHost, TargetPort: candidate.LocalPort}}
		if candidate.Kind == "local_forward" {
			spec.forwards[0].TargetPort = candidate.RemotePort
		}
	}
	if candidate.RemotePortPolicy == "" {
		candidate.RemotePortPolicy = "retry"
	}
	if err := validateRemotePortPolicy(candidate, spec.forwards); err != nil {
		return tunnelSpec{}, err
	}
	spec.cfg = candidate
	return spec, nil
}

func validPort(port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("port outside 1..65535")
	}
	return nil
}

func validHost(host string) error {
	if host == "" || strings.TrimSpace(host) != host || strings.ContainsAny(host, "/\\\x00\r\n\t ") {
		return fmt.Errorf("invalid host")
	}
	if strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return fmt.Errorf("invalid host")
	}
	return nil
}

func canonicalHost(host string) string {
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// BuildSerialSSHForwards 保留历史 COM 映射，为旧调用者跳过无效或重复设备。
// Manager 在接受计划前另行严格校验全部端口。
func BuildSerialSSHForwards(cfg *config.Config, logger *slog.Logger) []ForwardSpec {
	if logger == nil {
		logger = slog.Default()
	}
	seen := map[int]bool{}
	forwards := []ForwardSpec{}
	for _, portCfg := range cfg.Ports {
		port := gatewayssh.PortMapping(portCfg.Device, cfg)
		if port == 0 || seen[port] {
			logger.Warn("skipping unmappable or duplicate serial SSH port", "device", portCfg.Device)
			continue
		}
		seen[port] = true
		forwards = append(forwards, ForwardSpec{Label: portCfg.Device, RemotePort: port, TargetHost: "127.0.0.1", TargetPort: port})
	}
	return forwards
}

func validateListenerConflicts(specs map[string]tunnelSpec, cfg *config.Config) error {
	type localListener struct {
		name, bind string
		port       int
	}
	locals := []localListener{{name: "gateway HTTP", bind: "0.0.0.0", port: cfg.Gateway.HTTPPort}}
	serialPorts := map[int]bool{}
	for _, p := range cfg.Ports {
		number, err := strconv.Atoi(strings.TrimPrefix(p.Device, "COM"))
		if !strings.HasPrefix(p.Device, "COM") || number <= 0 || err != nil {
			return fmt.Errorf("invalid COM device %q", p.Device)
		}
		port := gatewayssh.PortMapping(p.Device, cfg)
		if validPort(port) != nil {
			return fmt.Errorf("invalid serial SSH port for device %q", p.Device)
		}
		if serialPorts[port] {
			return fmt.Errorf("duplicate serial SSH port %d", port)
		}
		serialPorts[port] = true
		locals = append(locals, localListener{name: "serial SSH " + p.Device, bind: "0.0.0.0", port: port})
	}
	remotes := map[string]string{}
	names := make([]string, 0, len(specs))
	for name := range specs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		spec := specs[name]
		if spec.cfg.Kind == "local_forward" {
			locals = append(locals, localListener{name: name, bind: spec.cfg.BindAddress, port: spec.cfg.LocalPort})
			continue
		}
		for _, forward := range spec.forwards {
			if validPort(forward.RemotePort) != nil || validPort(forward.TargetPort) != nil {
				return fmt.Errorf("tunnel %q: invalid forward port", name)
			}
			// 保守忽略远端 bind：同一 sshd endpoint 的同一端口不能重复占用。
			key := net.JoinHostPort(spec.cfg.Host, strconv.Itoa(spec.cfg.Port)) + "/" + strconv.Itoa(forward.RemotePort)
			if holder, exists := remotes[key]; exists {
				return fmt.Errorf("remote port %d conflict between %q and %q", forward.RemotePort, holder, name)
			}
			remotes[key] = name
		}
	}
	for i, listener := range locals {
		for _, previous := range locals[:i] {
			if listener.port == previous.port && bindsOverlap(listener.bind, previous.bind) {
				return fmt.Errorf("local port %d conflict between %q and %q", listener.port, previous.name, listener.name)
			}
		}
	}
	return nil
}

func bindsOverlap(a, b string) bool {
	a, b = canonicalHost(a), canonicalHost(b)
	if a == b || a == "0.0.0.0" || b == "0.0.0.0" || a == "::" || b == "::" || a == "" || b == "" {
		return true
	}
	// Prepare 不查询 DNS，主机名按可能重叠处理（localhost 可包含 IPv4/IPv6）。
	return net.ParseIP(a) == nil || net.ParseIP(b) == nil
}
