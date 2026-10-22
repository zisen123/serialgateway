package http

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/core"
	"github.com/zisen123/serialgateway/internal/tunnel"
)

func deleteTunnelE2E(t *testing.T, server *httptest.Server, name string, wantCode int) {
	t.Helper()
	request, err := http.NewRequest(http.MethodDelete, server.URL+"/api/tunnels/"+url.PathEscape(name), nil)
	if err != nil {
		t.Fatal(err)
	}
	client := server.Client()
	client.Timeout = 5 * time.Second
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != wantCode {
		t.Fatalf("DELETE %q: %d %s", name, response.StatusCode, body)
	}
	if wantCode == http.StatusOK {
		var result map[string]string
		if err := json.Unmarshal(body, &result); err != nil || result["name"] != name || result["status"] != "removed" {
			t.Fatalf("delete result: %s", body)
		}
	}
}

func assertDeletedConn(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var b [1]byte
	_, err := conn.Read(b[:])
	if err == nil {
		t.Fatal("deleted tunnel connection still readable")
	}
	if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatalf("deleted connection was not closed: %v", err)
	}
}

func waitDeletedListener(t *testing.T, relay *reloadE2ERelay, port int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for relay.address(port) != "" {
		if time.Now().After(deadline) {
			t.Fatal("remote listener not released")
		}
		<-time.After(10 * time.Millisecond)
	}
}

func TestDeleteTunnelReverseE2EReleasesOnlyTargetAndCanReAdd(t *testing.T) {
	relay := newReloadE2ERelay(t)
	target := newReloadE2EEcho(t)
	server, _ := newReloadE2EHTTP(t)
	first := relay.config("delete-first", "tcp")
	first.RemotePort, first.LocalPort = 31101, target
	second := relay.config("keep-second", "tcp")
	second.RemotePort, second.LocalPort = 31102, target
	postReloadE2E(t, server, core.Additions{ReverseTunnels: []config.ReverseTunnelConfig{first, second}})
	removedConn := waitReloadE2EEcho(t, func() string { return relay.address(first.RemotePort) }, "remove-me\n")
	keepConn := waitReloadE2EEcho(t, func() string { return relay.address(second.RemotePort) }, "keep-me\n")
	deleteTunnelE2E(t, server, first.Name, http.StatusOK)
	assertDeletedConn(t, removedConn)
	waitDeletedListener(t, relay, first.RemotePort)
	assertReloadE2EEcho(t, keepConn, "unchanged-after-delete\n")
	deleteTunnelE2E(t, server, first.Name, http.StatusNotFound)
	// 无关 reload 不复活删除项；同名同端口可以显式重新加载并更换目标。
	result := postReloadE2E(t, server, core.Additions{})
	if len(result.TunnelsAdded) != 0 {
		t.Fatalf("deleted tunnel resurrected: %+v", result)
	}
	first.LocalPort = newReloadE2EEcho(t)
	result = postReloadE2E(t, server, core.Additions{ReverseTunnels: []config.ReverseTunnelConfig{first}})
	if len(result.TunnelsAdded) != 1 {
		t.Fatalf("re-add failed: %+v", result)
	}
	waitReloadE2EEcho(t, func() string { return relay.address(first.RemotePort) }, "re-added\n")
	assertReloadE2EEcho(t, keepConn, "unchanged-after-re-add\n")
	deleteTunnelE2E(t, server, first.Name, http.StatusOK)
	waitDeletedListener(t, relay, first.RemotePort)
	first.Name = "port-reuse-third"
	postReloadE2E(t, server, core.Additions{ReverseTunnels: []config.ReverseTunnelConfig{first}})
	waitReloadE2EEcho(t, func() string { return relay.address(first.RemotePort) }, "port-reused-by-another-name\n")
	assertReloadE2EEcho(t, keepConn, "unchanged-after-port-reuse\n")
}

func TestDeleteTunnelLocalForwardE2EReleasesPort(t *testing.T) {
	relay := newReloadE2ERelay(t)
	target := newReloadE2EEcho(t)
	server, cfg := newReloadE2EHTTP(t)
	_, port := availableCOM(t, cfg.SSH.BasePort)
	entry := relay.config("local-delete", "local_forward")
	entry.LocalPort, entry.RemotePort = port, target
	postReloadE2E(t, server, core.Additions{ReverseTunnels: []config.ReverseTunnelConfig{entry}})
	conn := waitReloadE2EEcho(t, func() string { return fmt.Sprintf("127.0.0.1:%d", port) }, "local-delete\n")
	deleteTunnelE2E(t, server, entry.Name, http.StatusOK)
	assertDeletedConn(t, conn)
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("deleted local port not released: %v", err)
	}
	ln.Close()
	postReloadE2E(t, server, core.Additions{ReverseTunnels: []config.ReverseTunnelConfig{entry}})
	waitReloadE2EEcho(t, func() string { return fmt.Sprintf("127.0.0.1:%d", port) }, "local-re-added\n")
}

func TestDeleteTunnelSerialE2EStopsAllDeltaChildrenButKeepsMappings(t *testing.T) {
	relay := newReloadE2ERelay(t)
	server, cfg := newReloadE2EHTTP(t)
	firstDevice, firstPort := availableCOM(t, cfg.SSH.BasePort)
	entry := relay.config("", "serial_ssh")
	postReloadE2E(t, server, core.Additions{Ports: []config.PortConfig{{Device: firstDevice}}, SerialSSHTunnel: &entry})
	first := waitReloadE2ESerialSSH(t, relay, firstPort)
	secondDevice, secondPort := availableCOM(t, cfg.SSH.BasePort)
	postReloadE2E(t, server, core.Additions{Ports: []config.PortConfig{{Device: secondDevice}}})
	second := waitReloadE2ESerialSSH(t, relay, secondPort)
	deleteTunnelE2E(t, server, "serial_ssh_tunnel", http.StatusOK)
	waitDeletedListener(t, relay, firstPort)
	waitDeletedListener(t, relay, secondPort)
	for _, client := range []interface {
		Wait() error
		Close() error
	}{first, second} {
		done := make(chan error, 1)
		go func(c interface {
			Wait() error
			Close() error
		}) {
			done <- c.Wait()
		}(client)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			client.Close()
			t.Fatal("serial child remains connected")
		}
	}
	response, err := server.Client().Get(server.URL + "/api/mappings")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var m struct {
		Mappings []map[string]interface{} `json:"mappings"`
	}
	if err := json.NewDecoder(response.Body).Decode(&m); err != nil {
		t.Fatal(err)
	}
	if len(m.Mappings) != 2 {
		t.Fatalf("serial mappings removed: %+v", m)
	}
	for _, port := range []int{firstPort, secondPort} {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err != nil {
			t.Fatalf("local serial mapping stopped: %v", err)
		}
		conn.Close()
	}
	postReloadE2E(t, server, core.Additions{SerialSSHTunnel: &entry})
	waitReloadE2ESerialSSH(t, relay, firstPort)
	waitReloadE2ESerialSSH(t, relay, secondPort)
}

func TestDeleteTunnelYAMLIsUnchangedAndReloadRestoresLegacySlots(t *testing.T) {
	gw, runtime, _ := reloadGateway(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	path := filepath.Join(t.TempDir(), "config.yaml")
	data := []byte(fmt.Sprintf("reverse_tunnels:\n  - host: 127.0.0.1\n    port: %d\n    password: test\n    remote_port: 31110\n    local_port: 22\n  - host: 127.0.0.1\n    port: %d\n    password: test\n    remote_port: 31111\n    local_port: 22\n", port, port))
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	// 初始加载允许旧无名配置，热新增仍需显式名称。
	cfg := *runtime.Config()
	cfg.ReverseTunnels = []config.ReverseTunnelConfig{
		{Host: "127.0.0.1", Port: port, Password: "test", RemotePort: 31110, LocalPort: 22},
		{Host: "127.0.0.1", Port: port, Password: "test", RemotePort: 31111, LocalPort: 22},
	}
	pm := core.NewPortManager(&cfg, gw.logger)
	runtime = core.NewRuntime(&cfg, pm, tunnel.NewManager(gw.logger))
	t.Cleanup(runtime.Shutdown)
	if err := runtime.StartTunnels(); err != nil {
		t.Fatal(err)
	}
	gw = NewGatewayWithRuntime(runtime, pm, path, gw.logger)
	handler := gw.Handler()
	w := requestJSON(t, handler, "DELETE", "/api/tunnels/"+url.PathEscape("reverse_tunnels[0]"), nil)
	if w.Code != 200 {
		t.Fatalf("DELETE legacy: %d %s", w.Code, w.Body.String())
	}
	status := runtime.Tunnels()
	if len(status) != 1 || status[0].Name != "reverse_tunnels[1]" {
		t.Fatalf("legacy names shifted: %+v", status)
	}
	w = requestJSON(t, handler, "POST", "/api/reload", core.Additions{})
	if w.Code != 202 || len(runtime.Tunnels()) != 1 {
		t.Fatalf("empty reload restored deleted tunnel: %s", w.Body.String())
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, data) {
		t.Fatal("DELETE changed startup YAML")
	}
	explicit := cfg.ReverseTunnels[0]
	explicit.Name = "reverse_tunnels[0]"
	w = requestJSON(t, handler, "POST", "/api/reload", core.Additions{ReverseTunnels: []config.ReverseTunnelConfig{explicit}})
	if w.Code != 202 || len(runtime.Tunnels()) != 2 {
		t.Fatalf("explicit legacy re-add failed: %d %s", w.Code, w.Body.String())
	}
	w = requestJSON(t, handler, "DELETE", "/api/tunnels/"+url.PathEscape("reverse_tunnels[0]"), nil)
	if w.Code != 200 {
		t.Fatalf("second legacy delete: %d %s", w.Code, w.Body.String())
	}
	w = requestJSON(t, handler, "POST", "/api/reload", nil)
	if w.Code != 202 || len(runtime.Tunnels()) != 2 {
		t.Fatalf("YAML did not restore deleted tunnel: %d %s", w.Code, w.Body.String())
	}
}

func TestDeleteTunnelEscapedNameCanBeAddressed(t *testing.T) {
	relay := newReloadE2ERelay(t)
	server, _ := newReloadE2EHTTP(t)
	entry := relay.config("folder/含空格 name", "tcp")
	entry.RemotePort, entry.LocalPort = 31119, newReloadE2EEcho(t)
	postReloadE2E(t, server, core.Additions{ReverseTunnels: []config.ReverseTunnelConfig{entry}})
	waitReloadE2EEcho(t, func() string { return relay.address(entry.RemotePort) }, "encoded-name\n")
	deleteTunnelE2E(t, server, entry.Name, http.StatusOK)
	waitDeletedListener(t, relay, entry.RemotePort)
}

func TestDeleteTunnelRequestValidation(t *testing.T) {
	gw, runtime, _ := reloadGateway(t)
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{"DELETE", "/api/tunnels/", 400}, {"DELETE", "/api/tunnels/name/extra", 400},
		{"GET", "/api/tunnels/missing", 405}, {"DELETE", "/api/tunnels/missing", 404},
	} {
		w := requestJSON(t, gw.Handler(), tc.method, tc.path, nil)
		if w.Code != tc.code {
			t.Errorf("%s %s = %d want %d", tc.method, tc.path, w.Code, tc.code)
		}
	}
	runtime.Shutdown()
	w := requestJSON(t, gw.Handler(), "DELETE", "/api/tunnels/missing", nil)
	if w.Code != 503 {
		t.Fatalf("stopped runtime: %d %s", w.Code, w.Body.String())
	}
}
