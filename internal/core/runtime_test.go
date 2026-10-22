package core

import (
	"log/slog"
	"net"
	"testing"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/tunnel"
)

func TestRuntimeConfigSnapshotsAreIndependent(t *testing.T) {
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	cfg.Ports = []config.PortConfig{{Device: "COM3"}}
	pm := NewPortManager(cfg, slog.Default())
	rt := NewRuntime(cfg, pm, tunnel.NewManager(slog.Default()))
	defer rt.Shutdown()
	cfg.Ports[0].Device = "COM8"
	copy := rt.Config()
	if copy.Ports[0].Device != "COM3" {
		t.Fatal("runtime retained input aliases")
	}
	copy.Ports[0].Device = "COM9"
	if rt.Config().Ports[0].Device != "COM3" {
		t.Fatal("runtime exposed mutable configuration")
	}
}

func TestRuntimeRejectsChangesToExistingUnnamedTunnel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{{Host: "127.0.0.1", Port: port, Password: "test", RemotePort: 15001, LocalPort: 22}}}
	config.ApplyDefaults(cfg)
	pm := NewPortManager(cfg, slog.Default())
	rt := NewRuntime(cfg, pm, tunnel.NewManager(slog.Default()))
	defer rt.Shutdown()
	if err := rt.StartTunnels(); err != nil {
		t.Fatal(err)
	}
	add := Resources(cfg)
	if _, err := rt.Apply(add); err != nil {
		t.Fatalf("legacy unnamed tunnel should be idempotent: %v", err)
	}
	add.ReverseTunnels[0].LocalPort = 23
	if _, err := rt.Apply(add); err == nil {
		t.Fatal("changed unnamed tunnel accepted")
	}
	if rt.Config().ReverseTunnels[0].LocalPort != 22 {
		t.Fatal("failed request changed configuration")
	}
}

func TestRuntimeStoppedRejectsNewResources(t *testing.T) {
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	pm := NewPortManager(cfg, slog.Default())
	rt := NewRuntime(cfg, pm, tunnel.NewManager(slog.Default()))
	rt.Shutdown()
	rt.Shutdown()
	if _, err := rt.Apply(Additions{}); err == nil {
		t.Fatal("stopped runtime accepted reload")
	}
	if _, err := rt.AddMapping("COM3"); err == nil {
		t.Fatal("stopped runtime accepted mapping")
	}
	if err := rt.StartTunnels(); err == nil {
		t.Fatal("stopped runtime accepted startup")
	}
}
