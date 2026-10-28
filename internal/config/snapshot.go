package config

// Clone 返回独立配置快照，避免运行中的会话读取到后续请求的修改。
func Clone(cfg *Config) *Config {
	copy := *cfg
	copy.Ports = append([]PortConfig(nil), cfg.Ports...)
	copy.ReverseTunnels = append([]ReverseTunnelConfig(nil), cfg.ReverseTunnels...)
	copy.SSH.Auth.PublicKeys = append([]string(nil), cfg.SSH.Auth.PublicKeys...)
	copy.SerialDiscovery.Exclude = append([]string(nil), cfg.SerialDiscovery.Exclude...)
	return &copy
}
