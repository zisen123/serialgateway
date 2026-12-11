package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestADBServerConfigDefaultsAndYAML(t *testing.T) {
	cfg := &Config{}
	ApplyDefaults(cfg)
	if cfg.ADBServer.Disabled || cfg.ADBServer.StartupTimeout != 10*time.Second {
		t.Fatalf("默认配置=%+v", cfg.ADBServer)
	}
	for _, duration := range []string{"3s", "", "0s", "-1s"} {
		t.Run(duration, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			content := "adb_server:\n  disabled: true\n  executable: 'C:/tools/platform-tools/adb.exe'\n  startup_timeout: '" + duration + "'\n"
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			want := 10 * time.Second
			if duration == "3s" {
				want = 3 * time.Second
			}
			if !cfg.ADBServer.Disabled || cfg.ADBServer.StartupTimeout != want || cfg.ADBServer.Executable != "C:/tools/platform-tools/adb.exe" {
				t.Fatalf("配置=%+v", cfg.ADBServer)
			}
			copy := Clone(cfg)
			copy.ADBServer.Disabled = false
			if !cfg.ADBServer.Disabled {
				t.Fatal("修改副本影响原配置")
			}
			raw, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			var decoded Config
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			if decoded.ADBServer != cfg.ADBServer {
				t.Fatal("JSON往返丢失ADB配置")
			}
		})
	}
}

func TestADBServerInvalidDuration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("adb_server: {startup_timeout: invalid}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("接受无效时长")
	}
}
