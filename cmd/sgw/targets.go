package main

import (
	"fmt"
	"strings"
)

// Target is a fully resolved server/device pair.
type Target struct {
	Server ServerConfig
	Device string
	Raw    string
}

// Label renders the canonical "server/device" (or just "server") form.
func (t *Target) Label() string {
	if t.Device == "" {
		return t.Server.Name
	}
	return t.Server.Name + "/" + t.Device
}

// Resolver turns user-supplied targets, aliases and flags into Targets.
type Resolver struct {
	cfg        *Config
	serverFlag string
	deviceFlag string
}

func newResolver(cfg *Config, serverFlag, deviceFlag string) *Resolver {
	return &Resolver{cfg: cfg, serverFlag: strings.TrimSpace(serverFlag), deviceFlag: strings.TrimSpace(deviceFlag)}
}

func (r *Resolver) candidateNames() string {
	names := r.cfg.serverNames()
	if len(names) == 0 {
		return "(无)"
	}
	return strings.Join(names, ", ")
}

func (r *Resolver) lookupServer(name string) (*ServerConfig, *CLIError) {
	if srv, ok := r.cfg.serverByName(name); ok {
		return srv, nil
	}
	return nil, configError(
		fmt.Sprintf("未知 server %q", name),
		"已配置的 server: "+r.candidateNames()+"；用 sgw servers 查看",
	)
}

// resolveServer picks --server, then the sole server, then the default one.
// It never guesses when several servers are configured.
func (r *Resolver) resolveServer() (*ServerConfig, *CLIError) {
	if r.serverFlag != "" {
		return r.lookupServer(r.serverFlag)
	}
	if len(r.cfg.Servers) == 1 {
		return &r.cfg.Servers[0], nil
	}
	if srv, ok := r.cfg.defaultServer(); ok {
		return srv, nil
	}
	if len(r.cfg.Servers) == 0 {
		return nil, configError(
			"尚未配置任何 server",
			"创建 "+"~/.config/sgw/config.yaml（Windows: %APPDATA%\\sgw\\config.yaml）或使用 --config 指定",
		)
	}
	return nil, configError(
		"存在多台 server 且未指定 default: "+r.candidateNames(),
		"用 server/device 形式或 --server 指定目标；也可在配置中给一台 server 加 default: true",
	)
}

func (r *Resolver) checkServerFlag(name string) *CLIError {
	if r.serverFlag != "" && r.serverFlag != name {
		return usageError(
			fmt.Sprintf("--server %q 与目标中的 server %q 冲突", r.serverFlag, name),
			"只保留一种 server 指定方式",
		)
	}
	return nil
}

func (r *Resolver) checkDeviceFlag(device string) *CLIError {
	if r.deviceFlag != "" && r.deviceFlag != device {
		return usageError(
			fmt.Sprintf("--device %q 与目标中的 device %q 冲突", r.deviceFlag, device),
			"只保留一种 device 指定方式",
		)
	}
	return nil
}

// Resolve parses "server/device", an alias, or a bare device name.
func (r *Resolver) Resolve(raw string) (*Target, *CLIError) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if r.deviceFlag == "" {
			return nil, usageError(
				"需要指定 device",
				"用 server/device、alias 或 --device 指定；sgw mappings 可列出可用设备",
			)
		}
		srv, err := r.resolveServer()
		if err != nil {
			return nil, err
		}
		return &Target{Server: *srv, Device: r.deviceFlag, Raw: r.deviceFlag}, nil
	}

	if serverName, device, ok := strings.Cut(raw, "/"); ok {
		serverName = strings.TrimSpace(serverName)
		device = strings.TrimSpace(device)
		if serverName == "" || device == "" {
			return nil, usageError(
				fmt.Sprintf("目标 %q 格式无效", raw),
				"应写成 server/device，例如 office/COM3",
			)
		}
		if err := r.checkServerFlag(serverName); err != nil {
			return nil, err
		}
		if err := r.checkDeviceFlag(device); err != nil {
			return nil, err
		}
		srv, err := r.lookupServer(serverName)
		if err != nil {
			return nil, err
		}
		return &Target{Server: *srv, Device: device, Raw: raw}, nil
	}

	if alias, ok := r.cfg.Aliases[raw]; ok {
		if err := r.checkServerFlag(alias.Server); err != nil {
			return nil, err
		}
		if err := r.checkDeviceFlag(alias.Device); err != nil {
			return nil, err
		}
		srv, err := r.lookupServer(alias.Server)
		if err != nil {
			return nil, configError(
				fmt.Sprintf("alias %q 指向未知 server %q", raw, alias.Server),
				"已配置的 server: "+r.candidateNames()+"；检查配置中的 aliases",
			)
		}
		return &Target{Server: *srv, Device: alias.Device, Raw: raw}, nil
	}

	if err := r.checkDeviceFlag(raw); err != nil {
		return nil, err
	}
	srv, err := r.resolveServer()
	if err != nil {
		return nil, err
	}
	return &Target{Server: *srv, Device: raw, Raw: raw}, nil
}

// ResolveDevice resolves a bare device name against --server/default/single.
func (r *Resolver) ResolveDevice(device string) (*Target, *CLIError) {
	device = strings.TrimSpace(device)
	if device == "" {
		return nil, usageError("device 不能为空", "示例: --device COM3")
	}
	srv, err := r.resolveServer()
	if err != nil {
		return nil, err
	}
	return &Target{Server: *srv, Device: device, Raw: device}, nil
}

// ResolveServerOnly resolves the server side for list-style commands.
func (r *Resolver) ResolveServerOnly(raw string) (*ServerConfig, *CLIError) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return r.resolveServer()
	}
	if serverName, _, ok := strings.Cut(raw, "/"); ok {
		serverName = strings.TrimSpace(serverName)
		if serverName == "" {
			return nil, usageError(fmt.Sprintf("目标 %q 缺少 server 名称", raw), "应写成 server 或 server/device")
		}
		if err := r.checkServerFlag(serverName); err != nil {
			return nil, err
		}
		return r.lookupServer(serverName)
	}
	if alias, ok := r.cfg.Aliases[raw]; ok {
		if err := r.checkServerFlag(alias.Server); err != nil {
			return nil, err
		}
		return r.lookupServer(alias.Server)
	}
	if err := r.checkServerFlag(raw); err != nil {
		return nil, err
	}
	return r.lookupServer(raw)
}
