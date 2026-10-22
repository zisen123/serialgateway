package http

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/core"
	gossh "golang.org/x/crypto/ssh"
)

func deleteSerialE2E(t *testing.T, server *httptest.Server, device string, want int) {
	t.Helper()
	r, err := http.NewRequest(http.MethodDelete, server.URL+"/api/mappings/"+device, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := server.Client()
	client.Timeout = 5 * time.Second
	response, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var body map[string]interface{}
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != want {
		t.Fatalf("DELETE serial %s: %d %+v", device, response.StatusCode, body)
	}
	if want == 200 && (body["device"] != device || body["status"] != "removed") {
		t.Fatalf("unexpected response: %+v", body)
	}
}

func assertSerialSSHClosed(t *testing.T, client *gossh.Client) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- client.Wait() }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		client.Close()
		t.Fatal("deleted serial SSH still connected")
	}
}

func TestDeleteSerialSharedForwardKeepsOtherConnections(t *testing.T) {
	relay := newReloadE2ERelay(t)
	server, cfg := newReloadE2EHTTP(t)
	firstDevice, firstPort := availableCOM(t, cfg.SSH.BasePort)
	secondDevice, secondPort := availableCOM(t, cfg.SSH.BasePort)
	entry := relay.config("", "serial_ssh")
	// 同批新增两口，确保两个转发共享同一条 SSH 子连接。
	postReloadE2E(t, server, core.Additions{Ports: []config.PortConfig{{Device: firstDevice, Baudrate: 9600}, {Device: secondDevice, Baudrate: 57600}}, SerialSSHTunnel: &entry})
	removed := waitReloadE2ESerialSSH(t, relay, firstPort)
	kept := waitReloadE2ESerialSSH(t, relay, secondPort)
	deleteSerialE2E(t, server, firstDevice, 200)
	assertSerialSSHClosed(t, removed)
	waitDeletedListener(t, relay, firstPort)
	assertReloadE2ESerialSSHAlive(t, kept)
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", firstPort))
	if err != nil {
		t.Fatalf("local serial listener retained: %v", err)
	}
	ln.Close()
	response, err := server.Client().Get(server.URL + "/api/config")
	if err != nil {
		t.Fatal(err)
	}
	var current config.Config
	err = json.NewDecoder(response.Body).Decode(&current)
	response.Body.Close()
	if err != nil || len(current.Ports) != 1 || current.Ports[0].Device != secondDevice {
		t.Fatalf("deleted serial remains in config: %+v %v", current.Ports, err)
	}
	result := postReloadE2E(t, server, core.Additions{})
	if len(result.PortsAdded) != 0 || len(result.TunnelsAdded) != 0 {
		t.Fatalf("empty JSON restored serial: %+v", result)
	}
	deleteSerialE2E(t, server, firstDevice, 404)
	postReloadE2E(t, server, core.Additions{Ports: []config.PortConfig{{Device: firstDevice, Baudrate: 19200}}})
	waitReloadE2ESerialSSH(t, relay, firstPort)
	assertReloadE2ESerialSSHAlive(t, kept)
}

func TestDeleteSerialAcrossAllTunnelsAndEmptyLogical(t *testing.T) {
	firstRelay := newReloadE2ERelay(t)
	secondRelay := newReloadE2ERelay(t)
	server, cfg := newReloadE2EHTTP(t)
	device, port := availableCOM(t, cfg.SSH.BasePort)
	legacy := firstRelay.config("", "serial_ssh")
	extra := secondRelay.config("extra-serial", "serial_ssh")
	postReloadE2E(t, server, core.Additions{Ports: []config.PortConfig{{Device: device}}, SerialSSHTunnel: &legacy, ReverseTunnels: []config.ReverseTunnelConfig{extra}})
	first := waitReloadE2ESerialSSH(t, firstRelay, port)
	second := waitReloadE2ESerialSSH(t, secondRelay, port)
	deleteSerialE2E(t, server, device, 200)
	assertSerialSSHClosed(t, first)
	assertSerialSSHClosed(t, second)
	waitDeletedListener(t, firstRelay, port)
	waitDeletedListener(t, secondRelay, port)
	response, err := server.Client().Get(server.URL + "/api/tunnels")
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Tunnels []struct {
			Name     string
			Forwards []interface{}
		}
	}
	err = json.NewDecoder(response.Body).Decode(&state)
	response.Body.Close()
	if err != nil || len(state.Tunnels) != 2 {
		t.Fatalf("logical serial config removed: %+v %v", state, err)
	}
	for _, s := range state.Tunnels {
		if len(s.Forwards) != 0 {
			t.Fatalf("deleted serial forward remains: %+v", s)
		}
	}
	postReloadE2E(t, server, core.Additions{Ports: []config.PortConfig{{Device: device}}})
	waitReloadE2ESerialSSH(t, firstRelay, port)
	waitReloadE2ESerialSSH(t, secondRelay, port)
}

func TestDeleteSerialYAMLRestoreAndRecorderCleanup(t *testing.T) {
	gw, runtime, pm := reloadGateway(t)
	device, _ := availableCOM(t, runtime.Config().SSH.BasePort)
	path := filepath.Join(t.TempDir(), "serial.yaml")
	data := []byte(fmt.Sprintf("ports:\n  - device: %s\n    baudrate: 9600\n", device))
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	gw.configPath = path
	handler := gw.Handler()
	w := requestJSON(t, handler, "POST", "/api/reload", nil)
	if w.Code != 202 {
		t.Fatalf("load YAML: %d %s", w.Code, w.Body.String())
	}
	log := filepath.Join(runtime.Config().FileRecording.OutputDir, device)
	if _, err := os.Stat(log); err != nil {
		t.Fatal(err)
	}
	w = requestJSON(t, handler, "DELETE", "/api/mappings/"+device, nil)
	if w.Code != 200 || pm.GetServer(device) != nil || len(runtime.Config().Ports) != 0 {
		t.Fatalf("serial deletion incomplete: %d %s", w.Code, w.Body.String())
	}
	// Windows 上删除后立即重命名日志，确认录制器已关闭文件，不删除历史内容。
	if err := os.Rename(log, log+".retained"); err != nil {
		t.Fatalf("recorder file handle retained: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, data) {
		t.Fatal("DELETE changed YAML")
	}
	w = requestJSON(t, handler, "POST", "/api/reload", nil)
	if w.Code != 202 || pm.GetServer(device) == nil || pm.GetServer(device).Session().Baudrate() != 9600 {
		t.Fatalf("YAML did not restore serial: %d %s", w.Code, w.Body.String())
	}
}

func TestDeleteSerialTemporaryMappingAndStatus(t *testing.T) {
	gw, runtime, pm := reloadGateway(t)
	device, _ := availableCOM(t, runtime.Config().SSH.BasePort)
	w := requestJSON(t, gw.Handler(), "POST", "/api/mappings", map[string]string{"device": device})
	if w.Code != 201 {
		t.Fatalf("temporary mapping: %d %s", w.Code, w.Body.String())
	}
	w = requestJSON(t, gw.Handler(), "DELETE", "/api/mappings/"+device, nil)
	if w.Code != 200 || pm.GetServer(device) != nil {
		t.Fatalf("temporary mapping delete: %d %s", w.Code, w.Body.String())
	}
	w = requestJSON(t, gw.Handler(), "POST", "/api/reload", core.Additions{})
	if w.Code != 202 || pm.GetServer(device) != nil {
		t.Fatalf("temporary mapping resurrected: %s", w.Body.String())
	}
	w = requestJSON(t, gw.Handler(), "DELETE", "/api/mappings/"+device, nil)
	if w.Code != 404 {
		t.Fatalf("repeated delete: %d", w.Code)
	}
	runtime.Shutdown()
	w = requestJSON(t, gw.Handler(), "DELETE", "/api/mappings/"+device, nil)
	if w.Code != 503 {
		t.Fatalf("stopped runtime: %d", w.Code)
	}
}
