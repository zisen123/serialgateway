package main

import (
	"strings"
	"testing"
)

func multiServerConfig() *Config {
	return &Config{
		Servers: []ServerConfig{
			{Name: "office", URL: "http://office"},
			{Name: "lab", URL: "http://lab"},
		},
		Aliases: map[string]Alias{
			"board":   {Server: "office", Device: "COM3"},
			"ghost":   {Server: "nowhere", Device: "COM9"},
			"labpico": {Server: "lab", Device: "COM7"},
		},
	}
}

func TestResolveRejectsAmbiguousDevice(t *testing.T) {
	r := newResolver(multiServerConfig(), "", "")
	_, err := r.Resolve("COM3")
	if err == nil {
		t.Fatal("expected ambiguity error")
	}
	if err.Code != ExitUsage || err.Kind != "config" {
		t.Fatalf("err = %+v, want config error", err)
	}
	for _, name := range []string{"office", "lab"} {
		if !strings.Contains(err.Message, name) {
			t.Fatalf("message %q does not list %q", err.Message, name)
		}
	}
}

func TestResolveWithDefault(t *testing.T) {
	cfg := multiServerConfig()
	cfg.Servers[1].Default = true
	r := newResolver(cfg, "", "")
	target, err := r.Resolve("COM3")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if target.Server.Name != "lab" || target.Device != "COM3" {
		t.Fatalf("target = %+v", target)
	}
	if target.Label() != "lab/COM3" {
		t.Fatalf("label = %q", target.Label())
	}
}

func TestResolveForms(t *testing.T) {
	tests := []struct {
		name       string
		cfg        *Config
		serverFlag string
		deviceFlag string
		raw        string
		wantServer string
		wantDevice string
	}{
		{"explicit server/device", multiServerConfig(), "", "", "office/COM5", "office", "COM5"},
		{"alias", multiServerConfig(), "", "", "board", "office", "COM3"},
		{"alias to other server", multiServerConfig(), "", "", "labpico", "lab", "COM7"},
		{"bare device with server flag", multiServerConfig(), "lab", "", "COM4", "lab", "COM4"},
		{"device flag only", multiServerConfig(), "office", "COM6", "", "office", "COM6"},
		{"single server implied", &Config{Servers: []ServerConfig{{Name: "only", URL: "http://only"}}, Aliases: map[string]Alias{}}, "", "", "COM1", "only", "COM1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newResolver(tc.cfg, tc.serverFlag, tc.deviceFlag)
			target, err := r.Resolve(tc.raw)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if target.Server.Name != tc.wantServer || target.Device != tc.wantDevice {
				t.Fatalf("target = %s/%s, want %s/%s", target.Server.Name, target.Device, tc.wantServer, tc.wantDevice)
			}
		})
	}
}

func TestResolveErrors(t *testing.T) {
	tests := []struct {
		name       string
		serverFlag string
		deviceFlag string
		raw        string
		wantCode   int
		wantMsg    string
	}{
		{"unknown server", "", "", "nope/COM1", ExitUsage, "未知 server"},
		{"alias points nowhere", "", "", "ghost", ExitUsage, "未知 server"},
		{"server flag conflict", "lab", "", "office/COM3", ExitUsage, "冲突"},
		{"device flag conflict", "", "COM7", "office/COM3", ExitUsage, "冲突"},
		{"bad target", "", "", "office/", ExitUsage, "格式无效"},
		{"bare device needs server", "", "", "office", ExitUsage, "多台 server"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newResolver(multiServerConfig(), tc.serverFlag, tc.deviceFlag)
			_, err := r.Resolve(tc.raw)
			if err == nil {
				t.Fatal("expected error")
			}
			if err.Code != tc.wantCode {
				t.Fatalf("code = %d, want %d", err.Code, tc.wantCode)
			}
			if !strings.Contains(err.Message, tc.wantMsg) {
				t.Fatalf("message %q does not contain %q", err.Message, tc.wantMsg)
			}
		})
	}
}

func TestResolveMissingDevice(t *testing.T) {
	cfg := &Config{Servers: []ServerConfig{{Name: "only", URL: "http://only"}}, Aliases: map[string]Alias{}}
	r := newResolver(cfg, "", "")
	_, err := r.Resolve("")
	if err == nil || err.Code != ExitUsage || !strings.Contains(err.Message, "device") {
		t.Fatalf("err = %+v, want missing-device usage error", err)
	}
}

func TestResolveServerOnly(t *testing.T) {
	r := newResolver(multiServerConfig(), "", "")
	for _, raw := range []string{"office", "board", "office/COM3"} {
		srv, err := r.ResolveServerOnly(raw)
		if err != nil {
			t.Fatalf("ResolveServerOnly(%q): %v", raw, err)
		}
		if srv.Name != "office" {
			t.Fatalf("ResolveServerOnly(%q) = %s, want office", raw, srv.Name)
		}
	}
	if _, err := r.ResolveServerOnly(""); err == nil || err.Code != ExitUsage {
		t.Fatalf("empty target err = %+v, want ambiguity error", err)
	}
	if _, err := r.ResolveServerOnly("missing"); err == nil || err.Code != ExitUsage {
		t.Fatalf("unknown server err = %+v, want config error", err)
	}
}

func TestResolveDevice(t *testing.T) {
	r := newResolver(multiServerConfig(), "lab", "")
	target, err := r.ResolveDevice("COM8")
	if err != nil {
		t.Fatalf("ResolveDevice: %v", err)
	}
	if target.Server.Name != "lab" || target.Device != "COM8" {
		t.Fatalf("target = %+v", target)
	}
	if _, err := r.ResolveDevice(""); err == nil || err.Code != ExitUsage {
		t.Fatalf("empty device err = %+v", err)
	}
}
