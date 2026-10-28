package config

import "testing"

func TestCloneOwnsSlices(t *testing.T) {
	cfg := &Config{
		Ports:           []PortConfig{{Device: "COM3"}},
		ReverseTunnels:  []ReverseTunnelConfig{{Name: "board"}},
		SSH:             SSHConfig{Auth: SSHAuth{PublicKeys: []string{"key"}}},
		SerialDiscovery: SerialDiscoveryConfig{Exclude: []string{"COM1"}},
	}
	copy := Clone(cfg)
	copy.Ports[0].Device = "COM8"
	copy.ReverseTunnels[0].Name = "new"
	copy.SSH.Auth.PublicKeys[0] = "other"
	copy.SerialDiscovery.Exclude[0] = "COM2"
	if cfg.Ports[0].Device != "COM3" || cfg.ReverseTunnels[0].Name != "board" || cfg.SSH.Auth.PublicKeys[0] != "key" || cfg.SerialDiscovery.Exclude[0] != "COM1" {
		t.Fatal("configuration clone shares mutable slices")
	}
}
