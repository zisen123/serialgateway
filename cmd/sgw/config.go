package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config is the sgw client configuration loaded from YAML.
type Config struct {
	Servers []ServerConfig
	Aliases map[string]Alias
}

// ServerConfig describes one SerialGateway HTTP endpoint.
type ServerConfig struct {
	Name    string `yaml:"name" json:"name"`
	URL     string `yaml:"url" json:"url"`
	Default bool   `yaml:"default" json:"default"`
}

// Alias maps a short name to a server/device pair. In YAML it may be written
// either as "server/device" or as {server: ..., device: ...}.
type Alias struct {
	Server string `yaml:"server" json:"server"`
	Device string `yaml:"device" json:"device"`
}

// UnmarshalYAML accepts both the scalar and the mapping alias forms.
func (a *Alias) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		var raw string
		if err := node.Decode(&raw); err != nil {
			return err
		}
		server, device, ok := strings.Cut(strings.TrimSpace(raw), "/")
		server = strings.TrimSpace(server)
		device = strings.TrimSpace(device)
		if !ok || server == "" || device == "" {
			return fmt.Errorf("alias 值 %q 必须写成 server/device 或 {server, device}", raw)
		}
		a.Server, a.Device = server, device
		return nil
	case yaml.MappingNode:
		var raw struct {
			Server string `yaml:"server"`
			Device string `yaml:"device"`
		}
		if err := node.Decode(&raw); err != nil {
			return err
		}
		raw.Server = strings.TrimSpace(raw.Server)
		raw.Device = strings.TrimSpace(raw.Device)
		if raw.Server == "" || raw.Device == "" {
			return fmt.Errorf("alias 必须同时包含 server 和 device")
		}
		a.Server, a.Device = raw.Server, raw.Device
		return nil
	default:
		return fmt.Errorf("alias 值必须是字符串或映射")
	}
}

func emptyConfig() *Config {
	return &Config{Aliases: map[string]Alias{}}
}

// defaultConfigPath returns ~/.config/sgw/config.yaml on Unix and
// %APPDATA%\sgw\config.yaml on Windows.
func defaultConfigPath() (string, error) {
	return defaultConfigPathFor(runtime.GOOS, os.Getenv("APPDATA"), os.UserConfigDir)
}

func defaultConfigPathFor(goos, appdata string, userConfigDir func() (string, error)) (string, error) {
	if goos == "windows" && strings.TrimSpace(appdata) != "" {
		return filepath.Join(appdata, "sgw", "config.yaml"), nil
	}
	dir, err := userConfigDir()
	if err != nil {
		return "", fmt.Errorf("定位用户配置目录失败: %w", err)
	}
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("无法确定用户配置目录")
	}
	return filepath.Join(dir, "sgw", "config.yaml"), nil
}

func expandHome(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return path
		}
		if path == "~" {
			return home
		}
		return filepath.Join(home, path[2:])
	}
	return path
}

type configSource struct {
	path     string
	required bool
}

// loadConfig resolves the configuration file precedence:
// --config, then SGW_CONFIG overlaid on the default path.
func loadConfig(flagPath, envPath string) (*Config, error) {
	defPath, err := defaultConfigPath()
	if err != nil {
		if strings.TrimSpace(flagPath) == "" && strings.TrimSpace(envPath) == "" {
			return nil, err
		}
		defPath = ""
	}
	return loadConfigFrom(flagPath, envPath, defPath)
}

func loadConfigFrom(flagPath, envPath, defPath string) (*Config, error) {
	flagPath = expandHome(flagPath)
	envPath = expandHome(envPath)
	defPath = expandHome(defPath)

	var sources []configSource
	if flagPath != "" {
		// An explicit --config replaces every lower-precedence source.
		sources = append(sources, configSource{path: flagPath, required: true})
	} else {
		if defPath != "" && fileExists(defPath) {
			sources = append(sources, configSource{path: defPath})
		}
		if envPath != "" && !samePath(envPath, defPath) {
			sources = append(sources, configSource{path: envPath, required: true})
		}
	}

	cfg := emptyConfig()
	for _, src := range sources {
		data, err := os.ReadFile(src.path)
		if err != nil {
			if os.IsNotExist(err) && !src.required {
				continue
			}
			return nil, fmt.Errorf("读取配置文件 %s 失败: %w", src.path, err)
		}
		layer, err := parseConfig(data)
		if err != nil {
			return nil, fmt.Errorf("解析配置文件 %s 失败: %w", src.path, err)
		}
		cfg = MergeConfig(cfg, layer)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// MergeConfig overlays servers by name and aliases by key. Existing server
// order is preserved; overlay entries with new names are appended.
func MergeConfig(base, overlay *Config) *Config {
	out := emptyConfig()
	if base != nil {
		for _, s := range base.Servers {
			out.Servers = append(out.Servers, s)
		}
		for k, v := range base.Aliases {
			out.Aliases[k] = v
		}
	}
	if overlay == nil {
		return out
	}
	index := make(map[string]int, len(out.Servers))
	for i, s := range out.Servers {
		index[s.Name] = i
	}
	for _, s := range overlay.Servers {
		if i, ok := index[s.Name]; ok {
			out.Servers[i] = s
			continue
		}
		index[s.Name] = len(out.Servers)
		out.Servers = append(out.Servers, s)
	}
	for k, v := range overlay.Aliases {
		out.Aliases[k] = v
	}
	return out
}

func parseConfig(data []byte) (*Config, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	cfg := emptyConfig()
	if len(doc.Content) == 0 {
		return cfg, nil
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		return cfg, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("配置根节点必须是映射")
	}

	seenServers := map[string]bool{}
	for i := 0; i+1 < len(root.Content); i += 2 {
		key := root.Content[i].Value
		value := root.Content[i+1]
		switch key {
		case "servers":
			if value.Kind != yaml.SequenceNode {
				return nil, fmt.Errorf("servers 必须是列表")
			}
			for n, item := range value.Content {
				var sc ServerConfig
				if err := item.Decode(&sc); err != nil {
					return nil, fmt.Errorf("servers[%d]: %w", n, err)
				}
				sc.Name = strings.TrimSpace(sc.Name)
				if sc.Name == "" {
					return nil, fmt.Errorf("servers[%d]: name 不能为空", n)
				}
				if seenServers[sc.Name] {
					return nil, fmt.Errorf("server 名称重复: %q", sc.Name)
				}
				seenServers[sc.Name] = true
				normalized, err := normalizeURL(sc.URL)
				if err != nil {
					return nil, fmt.Errorf("server %q: %w", sc.Name, err)
				}
				sc.URL = normalized
				cfg.Servers = append(cfg.Servers, sc)
			}
		case "aliases":
			if value.Kind != yaml.MappingNode {
				return nil, fmt.Errorf("aliases 必须是映射")
			}
			for j := 0; j+1 < len(value.Content); j += 2 {
				name := strings.TrimSpace(value.Content[j].Value)
				if name == "" {
					return nil, fmt.Errorf("alias 名称不能为空")
				}
				if _, dup := cfg.Aliases[name]; dup {
					return nil, fmt.Errorf("alias 重名: %q", name)
				}
				var a Alias
				if err := value.Content[j+1].Decode(&a); err != nil {
					return nil, fmt.Errorf("alias %q: %w", name, err)
				}
				cfg.Aliases[name] = a
			}
		}
	}
	return cfg, nil
}

func (c *Config) validate() error {
	seen := make(map[string]bool, len(c.Servers))
	var defaults []string
	for _, s := range c.Servers {
		if s.Name == "" {
			return fmt.Errorf("server name 不能为空")
		}
		if seen[s.Name] {
			return fmt.Errorf("server 名称重复: %q", s.Name)
		}
		seen[s.Name] = true
		if s.Default {
			defaults = append(defaults, s.Name)
		}
	}
	if len(defaults) > 1 {
		sort.Strings(defaults)
		return fmt.Errorf("多个 server 同时标记 default: %s", strings.Join(defaults, ", "))
	}
	for name, a := range c.Aliases {
		if seen[name] {
			return fmt.Errorf("alias %q 与 server 同名", name)
		}
		if !seen[a.Server] {
			return fmt.Errorf("alias %q 指向未知 server %q", name, a.Server)
		}
		if strings.TrimSpace(a.Device) == "" {
			return fmt.Errorf("alias %q 缺少 device", name)
		}
	}
	return nil
}

func normalizeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("url 不能为空")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("url %q 无效: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("url %q 必须使用 http 或 https", raw)
	}
	if u.Host == "" {
		return "", fmt.Errorf("url %q 缺少主机名", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca, errA := filepath.Abs(filepath.Clean(a))
	cb, errB := filepath.Abs(filepath.Clean(b))
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ca == cb
}

func (c *Config) serverByName(name string) (*ServerConfig, bool) {
	for i := range c.Servers {
		if c.Servers[i].Name == name {
			return &c.Servers[i], true
		}
	}
	return nil, false
}

func (c *Config) defaultServer() (*ServerConfig, bool) {
	for i := range c.Servers {
		if c.Servers[i].Default {
			return &c.Servers[i], true
		}
	}
	return nil, false
}

func (c *Config) serverNames() []string {
	names := make([]string, 0, len(c.Servers))
	for _, s := range c.Servers {
		names = append(names, s.Name)
	}
	sort.Strings(names)
	return names
}
