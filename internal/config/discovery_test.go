package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestSerialDiscoveryDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "missing.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SerialDiscovery.Enabled || cfg.SerialDiscovery.ScanInterval != 5*time.Second || len(cfg.SerialDiscovery.Exclude) != 0 {
		t.Fatalf("unexpected discovery defaults: %+v", cfg.SerialDiscovery)
	}
	cfg.SerialDiscovery.ScanInterval = -time.Second
	ApplyDefaults(cfg)
	if cfg.SerialDiscovery.ScanInterval != 5*time.Second {
		t.Fatal("nonpositive interval must not cause a busy loop or ticker panic")
	}
}

func TestSerialDiscoveryYAMLAndJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("serial_discovery:\n  enabled: true\n  scan_interval: 2s\n  exclude: [COM3, COM25]\nserial_defaults: {baudrate: 9600}\nports: [{device: COM25, baudrate: 57600}]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := SerialDiscoveryConfig{Enabled: true, ScanInterval: 2 * time.Second, Exclude: []string{"COM3", "COM25"}}
	if !reflect.DeepEqual(cfg.SerialDiscovery, want) || cfg.SerialDefaults.Baudrate != 9600 || cfg.Ports[0].Baudrate != 57600 {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var copy Config
	if err := json.Unmarshal(data, &copy); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(copy.SerialDiscovery, want) {
		t.Fatalf("JSON discovery round trip: %+v", copy.SerialDiscovery)
	}
}

func TestSerialDiscoveryCloneOwnsExclude(t *testing.T) {
	cfg := &Config{SerialDiscovery: SerialDiscoveryConfig{Enabled: true, Exclude: []string{"COM3"}}}
	copy := Clone(cfg)
	copy.SerialDiscovery.Exclude[0] = "COM25"
	if cfg.SerialDiscovery.Exclude[0] != "COM3" {
		t.Fatal("discovery exclude aliases input configuration")
	}
}
