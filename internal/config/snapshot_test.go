package config

import "testing"

func TestCloneOwnsSlices(t *testing.T) {
	cfg := &Config{
		Ports:          []PortConfig{{Device: "COM3"}},
		ReverseTunnels: []ReverseTunnelConfig{{Name: "board"}},
		SSH:            SSHConfig{Auth: SSHAuth{PublicKeys: []string{"key"}}},
	}
	copy := Clone(cfg)
	copy.Ports[0].Device = "COM8"
	copy.ReverseTunnels[0].Name = "new"
	copy.SSH.Auth.PublicKeys[0] = "other"
	if cfg.Ports[0].Device != "COM3" || cfg.ReverseTunnels[0].Name != "board" || cfg.SSH.Auth.PublicKeys[0] != "key" {
		t.Fatal("configuration clone shares mutable slices")
	}
}
