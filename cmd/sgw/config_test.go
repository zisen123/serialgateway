package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultConfigPathFor(t *testing.T) {
	tests := []struct {
		name         string
		goos         string
		appdata      string
		userConfig   string
		userConfigFn func() (string, error)
		want         string
		wantErr      bool
	}{
		{
			name:       "windows appdata",
			goos:       "windows",
			appdata:    `C:\Users\me\AppData\Roaming`,
			userConfig: `C:\Users\me\AppData\Roaming`,
			want:       filepath.Join(`C:\Users\me\AppData\Roaming`, "sgw", "config.yaml"),
		},
		{
			name:       "windows without appdata falls back",
			goos:       "windows",
			userConfig: `C:\Users\me\AppData\Roaming`,
			want:       filepath.Join(`C:\Users\me\AppData\Roaming`, "sgw", "config.yaml"),
		},
		{
			name:       "linux",
			goos:       "linux",
			userConfig: "/home/me/.config",
			want:       filepath.Join("/home/me/.config", "sgw", "config.yaml"),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := tc.userConfig
			got, err := defaultConfigPathFor(tc.goos, tc.appdata, func() (string, error) { return dir, nil })
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseConfigAliasForms(t *testing.T) {
	data := []byte(`
servers:
  - name: office
    url: http://127.0.0.1:18080
  - name: lab
    url: 10.0.0.5:8080
    default: true
aliases:
  board1: office/COM3
  board2:
    server: lab
    device: COM7
`)
	cfg, err := parseConfig(data)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if len(cfg.Servers) != 2 {
		t.Fatalf("servers = %d, want 2", len(cfg.Servers))
	}
	if cfg.Servers[1].URL != "http://10.0.0.5:8080" {
		t.Fatalf("url not normalized: %q", cfg.Servers[1].URL)
	}
	if !cfg.Servers[1].Default {
		t.Fatal("lab should be default")
	}
	if got := cfg.Aliases["board1"]; got.Server != "office" || got.Device != "COM3" {
		t.Fatalf("board1 = %+v", got)
	}
	if got := cfg.Aliases["board2"]; got.Server != "lab" || got.Device != "COM7" {
		t.Fatalf("board2 = %+v", got)
	}
	if err := cfg.validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

func TestParseConfigRejectsBadInput(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "duplicate alias",
			yaml: "aliases:\n  a: srv/COM1\n  a: srv/COM2\n",
			want: "alias 重名",
		},
		{
			name: "duplicate server",
			yaml: "servers:\n  - name: a\n    url: http://a\n  - name: a\n    url: http://b\n",
			want: "server 名称重复",
		},
		{
			name: "alias without slash",
			yaml: "aliases:\n  a: COM1\n",
			want: "server/device",
		},
		{
			name: "bad alias map",
			yaml: "aliases:\n  a:\n    server: office\n",
			want: "server 和 device",
		},
		{
			name: "bad url",
			yaml: "servers:\n  - name: a\n    url: ftp://example.com\n",
			want: "http 或 https",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseConfig([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestConfigValidateRejectsAliasProblems(t *testing.T) {
	cfg := &Config{
		Servers: []ServerConfig{{Name: "office", URL: "http://office"}},
		Aliases: map[string]Alias{"ghost": {Server: "nowhere", Device: "COM3"}},
	}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "未知 server") {
		t.Fatalf("err = %v, want unknown server", err)
	}

	cfg = &Config{
		Servers: []ServerConfig{{Name: "office", URL: "http://office"}},
		Aliases: map[string]Alias{"office": {Server: "office", Device: "COM3"}},
	}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "同名") {
		t.Fatalf("err = %v, want name clash", err)
	}

	cfg = &Config{
		Servers: []ServerConfig{
			{Name: "a", URL: "http://a", Default: true},
			{Name: "b", URL: "http://b", Default: true},
		},
		Aliases: map[string]Alias{},
	}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "多个") {
		t.Fatalf("err = %v, want multiple defaults", err)
	}
}

func TestMergeConfig(t *testing.T) {
	base := &Config{
		Servers: []ServerConfig{
			{Name: "a", URL: "http://a"},
			{Name: "b", URL: "http://b"},
		},
		Aliases: map[string]Alias{"x": {Server: "a", Device: "COM1"}},
	}
	overlay := &Config{
		Servers: []ServerConfig{
			{Name: "b", URL: "http://b2"},
			{Name: "c", URL: "http://c"},
		},
		Aliases: map[string]Alias{"y": {Server: "c", Device: "COM2"}},
	}
	got := MergeConfig(base, overlay)
	if len(got.Servers) != 3 {
		t.Fatalf("servers = %d, want 3", len(got.Servers))
	}
	if got.Servers[0].Name != "a" || got.Servers[1].Name != "b" || got.Servers[2].Name != "c" {
		t.Fatalf("order = %v", got.Servers)
	}
	if got.Servers[1].URL != "http://b2" {
		t.Fatalf("b url = %q, want overlay", got.Servers[1].URL)
	}
	if len(got.Aliases) != 2 || got.Aliases["x"].Device != "COM1" || got.Aliases["y"].Device != "COM2" {
		t.Fatalf("aliases = %+v", got.Aliases)
	}
}

func writeTestFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func TestLoadConfigPrecedence(t *testing.T) {
	dir := t.TempDir()
	defPath := writeTestFile(t, dir, "default.yaml", `
servers:
  - name: a
    url: http://a-old
  - name: b
    url: http://b-old
aliases:
  x: a/COM1
`)
	envPath := writeTestFile(t, dir, "env.yaml", `
servers:
  - name: b
    url: http://b-new
aliases:
  y: b/COM2
`)
	flagPath := writeTestFile(t, dir, "flag.yaml", `
servers:
  - name: c
    url: http://c
aliases:
  z: c/COM3
`)

	t.Run("default only", func(t *testing.T) {
		cfg, err := loadConfigFrom("", "", defPath)
		if err != nil {
			t.Fatalf("loadConfigFrom: %v", err)
		}
		if len(cfg.Servers) != 2 || len(cfg.Aliases) != 1 {
			t.Fatalf("cfg = %+v", cfg)
		}
	})

	t.Run("env overlays default", func(t *testing.T) {
		cfg, err := loadConfigFrom("", envPath, defPath)
		if err != nil {
			t.Fatalf("loadConfigFrom: %v", err)
		}
		if len(cfg.Servers) != 2 {
			t.Fatalf("servers = %d, want 2 (merged)", len(cfg.Servers))
		}
		if cfg.Servers[1].Name != "b" || cfg.Servers[1].URL != "http://b-new" {
			t.Fatalf("b = %+v, want overridden", cfg.Servers[1])
		}
		if _, ok := cfg.Aliases["x"]; !ok {
			t.Fatal("default alias x lost")
		}
		if _, ok := cfg.Aliases["y"]; !ok {
			t.Fatal("env alias y missing")
		}
	})

	t.Run("explicit flag replaces all", func(t *testing.T) {
		cfg, err := loadConfigFrom(flagPath, envPath, defPath)
		if err != nil {
			t.Fatalf("loadConfigFrom: %v", err)
		}
		if len(cfg.Servers) != 1 || cfg.Servers[0].Name != "c" {
			t.Fatalf("cfg = %+v, want only flag file", cfg)
		}
		if _, ok := cfg.Aliases["x"]; ok {
			t.Fatal("lower precedence alias leaked into explicit config")
		}
	})

	t.Run("missing env file is an error", func(t *testing.T) {
		_, err := loadConfigFrom("", filepath.Join(dir, "missing.yaml"), defPath)
		if err == nil {
			t.Fatal("expected error for missing SGW_CONFIG file")
		}
	})

	t.Run("no sources is an empty config", func(t *testing.T) {
		cfg, err := loadConfigFrom("", "", "")
		if err != nil {
			t.Fatalf("loadConfigFrom: %v", err)
		}
		if len(cfg.Servers) != 0 || cfg.Aliases == nil {
			t.Fatalf("cfg = %+v", cfg)
		}
	})

	t.Run("missing default file is ignored", func(t *testing.T) {
		cfg, err := loadConfigFrom("", "", filepath.Join(dir, "nope.yaml"))
		if err != nil {
			t.Fatalf("loadConfigFrom: %v", err)
		}
		if len(cfg.Servers) != 0 {
			t.Fatalf("cfg = %+v", cfg)
		}
	})
}
