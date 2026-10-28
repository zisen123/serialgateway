package core

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"reflect"
	"sync"
	"testing"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/serial"
	"github.com/zisen123/serialgateway/internal/tunnel"
	gossh "golang.org/x/crypto/ssh"
)

// 只应答本机随机端口 SSH 转发协议，不绑定被转发端口、不打开串口。
// tunnel.Manager 的 factory mock 在 tunnel 包内不可访问，这里验证真实增量子连接。
type discoverySSHFixture struct {
	listener     net.Listener
	config       *gossh.ServerConfig
	mu           sync.Mutex
	clients      map[*gossh.ServerConn]map[int]bool
	requests     []int
	rejectCancel bool
}

func newDiscoverySSHFixture(t *testing.T) *discoverySSHFixture {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &gossh.ServerConfig{PasswordCallback: func(gossh.ConnMetadata, []byte) (*gossh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &discoverySSHFixture{listener: ln, config: cfg, clients: make(map[*gossh.ServerConn]map[int]bool)}
	t.Cleanup(func() { _ = ln.Close(); f.disconnect() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return f
}

func (f *discoverySSHFixture) serve(raw net.Conn) {
	server, channels, requests, err := gossh.NewServerConn(raw, f.config)
	if err != nil {
		_ = raw.Close()
		return
	}
	f.mu.Lock()
	f.clients[server] = make(map[int]bool)
	f.mu.Unlock()
	defer func() {
		_ = server.Close()
		f.mu.Lock()
		delete(f.clients, server)
		f.mu.Unlock()
	}()
	go func() {
		for channel := range channels {
			_ = channel.Reject(gossh.Prohibited, "discovery fixture")
		}
	}()
	for request := range requests {
		var payload struct {
			Host string
			Port uint32
		}
		switch request.Type {
		case "tcpip-forward", "cancel-tcpip-forward":
			if gossh.Unmarshal(request.Payload, &payload) != nil {
				_ = request.Reply(false, nil)
				continue
			}
			f.mu.Lock()
			accepted := request.Type == "tcpip-forward" || !f.rejectCancel
			if request.Type == "tcpip-forward" {
				f.clients[server][int(payload.Port)] = true
				f.requests = append(f.requests, int(payload.Port))
			} else if accepted {
				delete(f.clients[server], int(payload.Port))
			}
			f.mu.Unlock()
			_ = request.Reply(accepted, nil)
		default:
			_ = request.Reply(false, nil)
		}
	}
}

func (f *discoverySSHFixture) tunnelConfig(name string) config.ReverseTunnelConfig {
	return config.ReverseTunnelConfig{Name: name, Kind: "serial_ssh", Host: "127.0.0.1", Port: f.listener.Addr().(*net.TCPAddr).Port, User: "test", Password: "test", BindAddress: "127.0.0.1"}
}

func (f *discoverySSHFixture) snapshot() (map[int]*gossh.ServerConn, []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	active := make(map[int]*gossh.ServerConn)
	for client, ports := range f.clients {
		for port := range ports {
			active[port] = client
		}
	}
	return active, append([]int(nil), f.requests...)
}

func (f *discoverySSHFixture) disconnect() {
	f.mu.Lock()
	var clients []*gossh.ServerConn
	for client := range f.clients {
		clients = append(clients, client)
	}
	f.mu.Unlock()
	for _, client := range clients {
		_ = client.Close()
	}
}

func assertDiscoveryForwards(t *testing.T, rt *Runtime, devices []string) {
	t.Helper()
	statuses := rt.Tunnels()
	if len(statuses) != 3 {
		t.Fatalf("expected all three serial_ssh entries: %+v", statuses)
	}
	want := tunnel.BuildSerialSSHForwards(&config.Config{SSH: rt.Config().SSH, Ports: func() []config.PortConfig {
		var ports []config.PortConfig
		for _, device := range devices {
			ports = append(ports, config.PortConfig{Device: device})
		}
		return ports
	}()}, rt.pm.logger)
	for _, status := range statuses {
		if status.Kind != "serial_ssh" || !reflect.DeepEqual(status.Forwards, want) {
			t.Fatalf("%s forwards=%+v, want %+v", status.Name, status.Forwards, want)
		}
	}
}

func TestDiscoveryAllSerialSSHTunnelsDeltaDeleteAndReconnect(t *testing.T) {
	rt, cfg := discoveryTestRuntime(t)
	fixtures := []*discoverySSHFixture{newDiscoverySSHFixture(t), newDiscoverySSHFixture(t), newDiscoverySSHFixture(t)}
	cfg.SerialSSHTunnel = fixtures[0].tunnelConfig("")
	cfg.ReverseTunnels = []config.ReverseTunnelConfig{fixtures[1].tunnelConfig("serial-extra-a"), fixtures[2].tunnelConfig("serial-extra-b")}
	cfg.Ports = []config.PortConfig{{Device: "COM1"}, {Device: "COM2"}}
	config.ApplyDefaults(cfg)
	rt.cfg = config.Clone(cfg)
	rt.pm.UpdateConfig(cfg)
	_ = rt.pm.AutoStart()
	if err := rt.StartTunnels(); err != nil {
		t.Fatal(err)
	}
	port1, port2, port3 := cfg.SSH.BasePort+1, cfg.SSH.BasePort+2, cfg.SSH.BasePort+3
	oldConnections := make([]*gossh.ServerConn, len(fixtures))
	for i, fixture := range fixtures {
		waitDiscovery(t, func() bool {
			active, _ := fixture.snapshot()
			return active[port1] != nil && active[port2] != nil
		})
		active, _ := fixture.snapshot()
		if active[port1] != active[port2] {
			t.Fatal("configured serial ports should share initial connection")
		}
		oldConnections[i] = active[port2]
	}
	ports := []serial.PortInfo{{Device: "COM1"}, {Device: "COM2"}, {Device: "COM3"}}
	rt.discoverPorts(context.Background(), ports)
	assertDiscoveryForwards(t, rt, []string{"COM1", "COM2", "COM3"})
	for i, fixture := range fixtures {
		waitDiscovery(t, func() bool { active, _ := fixture.snapshot(); return active[port3] != nil })
		active, requests := fixture.snapshot()
		if active[port2] != oldConnections[i] || active[port3] == oldConnections[i] || len(requests) != 3 {
			t.Fatal("discovery restarted original SSH instead of adding only delta")
		}
	}
	if err := rt.RemoveMapping("COM1"); err != nil {
		t.Fatal(err)
	}
	assertDiscoveryForwards(t, rt, []string{"COM2", "COM3"})
	for i, fixture := range fixtures {
		active, _ := fixture.snapshot()
		if active[port1] != nil || active[port2] != oldConnections[i] {
			t.Fatal("DELETE revived removed forward or reconnected unrelated port")
		}
		fixture.disconnect()
		waitDiscovery(t, func() bool {
			active, requests := fixture.snapshot()
			return len(requests) >= 5 && active[port2] != nil && active[port3] != nil && active[port2] != oldConnections[i]
		})
		active, requests := fixture.snapshot()
		if active[port1] != nil {
			t.Fatal("removed port revived after SSH reconnect")
		}
		for _, port := range requests[3:] {
			if port == port1 {
				t.Fatal("reconnect requested a manually deleted port")
			}
		}
	}
	rt.discoverPorts(context.Background(), nil)   // 拔出。
	rt.discoverPorts(context.Background(), ports) // 重新插入。
	assertDiscoveryForwards(t, rt, []string{"COM2", "COM3"})
	if rt.pm.GetServer("COM1") != nil || rt.pm.GetServer("COM3").Session().IsConnected() {
		t.Fatal("scan revived deleted port or opened real COM")
	}
}

func TestDiscoveryPartialTunnelDeleteFailureSuppressesBeforeRemoval(t *testing.T) {
	rt, cfg := discoveryTestRuntime(t)
	first, second := newDiscoverySSHFixture(t), newDiscoverySSHFixture(t)
	second.rejectCancel = true
	cfg.SerialSSHTunnel = first.tunnelConfig("")
	cfg.ReverseTunnels = []config.ReverseTunnelConfig{second.tunnelConfig("serial-extra")}
	cfg.Ports = []config.PortConfig{{Device: "COM1"}, {Device: "COM2"}}
	config.ApplyDefaults(cfg)
	rt.cfg = config.Clone(cfg)
	rt.pm.UpdateConfig(cfg)
	_ = rt.pm.AutoStart()
	if err := rt.StartTunnels(); err != nil {
		t.Fatal(err)
	}
	port := cfg.SSH.BasePort + 1
	for _, fixture := range []*discoverySSHFixture{first, second} {
		waitDiscovery(t, func() bool { active, _ := fixture.snapshot(); return active[port] != nil })
	}
	if err := rt.RemoveMapping("COM1"); err == nil || !rt.suppressed["COM1"] {
		t.Fatal("partial remote DELETE failure did not establish suppression first")
	}
	active, requests := first.snapshot()
	if active[port] != nil {
		t.Fatal("successful partial removal not applied")
	}
	oldRequests := len(requests)
	// 模拟本地部分删除，发现不得尝试重新创建；否则原配置会重建成功撤销的监听。
	if err := rt.pm.RemoveMapping("COM1"); err != nil {
		t.Fatal(err)
	}
	rt.discoverPorts(context.Background(), []serial.PortInfo{{Device: "COM1"}})
	_, requests = first.snapshot()
	if rt.pm.GetServer("COM1") != nil || len(requests) != oldRequests {
		t.Fatal("partial DELETE resurrected local mapping or successful remote cancellation")
	}
	second.mu.Lock()
	second.rejectCancel = false
	second.mu.Unlock()
	if err := rt.RemoveMapping("COM1"); err != nil {
		t.Fatalf("DELETE retry: %v", err)
	}
	if _, err := rt.Apply(Additions{Ports: []config.PortConfig{{Device: "COM1"}}}); err != nil || rt.suppressed["COM1"] {
		t.Fatalf("successful explicit add must clear suppression after DELETE retry: %v", err)
	}
}

func TestDiscoveryTunnelConflictIsolatedAndRetried(t *testing.T) {
	rt, cfg := discoveryTestRuntime(t)
	fixture := newDiscoverySSHFixture(t)
	cfg.SerialSSHTunnel = fixture.tunnelConfig("")
	cfg.ReverseTunnels = []config.ReverseTunnelConfig{{Name: "conflict", Host: "127.0.0.1", Port: cfg.SerialSSHTunnel.Port, Password: "test", RemotePort: cfg.SSH.BasePort + 1, LocalPort: 80}}
	config.ApplyDefaults(cfg)
	rt.cfg = config.Clone(cfg)
	rt.pm.UpdateConfig(cfg)
	if err := rt.StartTunnels(); err != nil {
		t.Fatal(err)
	}
	ports := []serial.PortInfo{{Device: "COM1"}, {Device: "COM2"}}
	rt.discoverPorts(context.Background(), ports)
	if rt.pm.GetServer("COM1") != nil || rt.pm.GetServer("COM2") == nil || len(rt.Config().Ports) != 1 {
		t.Fatal("tunnel port conflict blocked unrelated discovered device")
	}
	if err := rt.RemoveTunnel("conflict"); err != nil {
		t.Fatal(err)
	}
	rt.discoverPorts(context.Background(), ports)
	if rt.pm.GetServer("COM1") == nil || len(rt.Config().Ports) != 2 {
		t.Fatal("tunnel conflict did not retry after conflict removed")
	}
}
