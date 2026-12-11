package http

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/core"
	"github.com/zisen123/serialgateway/internal/tunnel"
)

func reloadGateway(t *testing.T) (*Gateway, *core.Runtime, *core.PortManager) {
	t.Helper()
	t.Chdir(t.TempDir())
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	cfg.FileRecording.OutputDir = filepath.Join(t.TempDir(), "logs")
	pm := core.NewPortManager(cfg, slog.Default())
	runtime := core.NewRuntime(cfg, pm, tunnel.NewManager(slog.Default()))
	t.Cleanup(runtime.Shutdown)
	return NewGatewayWithRuntime(runtime, pm, "", slog.Default()), runtime, pm
}

var testPortCursor atomic.Uint32

func availableCOM(t *testing.T, base int) (string, int) {
	t.Helper()
	// 不从系统临时客户端端口范围选监听，避免反复测试时被拨号或 TIME_WAIT 抢占。
	for i := 0; i < 10000; i++ {
		port := 20000 + int(testPortCursor.Add(1)%10000)
		if port <= base {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			continue
		}
		ln.Close()
		return fmt.Sprintf("COM%d", port-base), port
	}
	t.Fatal("no available serial SSH test port")
	return "", 0
}

func requestJSON(t *testing.T, handler http.Handler, method, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(method, path, bytes.NewReader(data)))
	return w
}

func TestReloadRejectsUnsafeADBReclaimBeforeStartingPorts(t *testing.T) {
	gw, runtime, pm := reloadGateway(t)
	device, _ := availableCOM(t, runtime.Config().SSH.BasePort)
	body := core.Additions{
		Ports: []config.PortConfig{{Device: device}},
		ReverseTunnels: []config.ReverseTunnelConfig{{
			Name: "unsafe-adb", Host: "127.0.0.1", User: "test", Password: "test",
			RemotePort: 18090, LocalPort: 5037, TargetHost: "127.0.0.1", BindAddress: "127.0.0.1",
			RemotePortPolicy: "reclaim_adb",
		}},
	}
	w := requestJSON(t, gw.Handler(), "POST", "/api/reload", body)
	if w.Code != 400 || pm.GetServer(device) != nil || len(runtime.Config().Ports) != 0 || len(runtime.Config().ReverseTunnels) != 0 {
		t.Fatalf("unsafe reclaim had side effects: %d %s", w.Code, w.Body.String())
	}
}

func TestReloadAddsPortWithBaudrateAndIsIdempotent(t *testing.T) {
	gw, runtime, pm := reloadGateway(t)
	device, port := availableCOM(t, runtime.Config().SSH.BasePort)
	body := core.Additions{Ports: []config.PortConfig{{Device: device, Baudrate: 9600}}}
	handler := gw.Handler()
	w := requestJSON(t, handler, "POST", "/api/reload", body)
	if w.Code != 202 {
		t.Fatalf("reload: %d %s", w.Code, w.Body.String())
	}
	srv := pm.GetServer(device)
	if srv == nil || !srv.IsRunning() || srv.Session().Baudrate() != 9600 {
		t.Fatal("new mapping not running with requested baudrate")
	}
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("SSH port not listening: %v", err)
	}
	conn.Close()
	w = requestJSON(t, handler, "POST", "/api/reload", body)
	var result core.ReloadResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 202 || len(result.PortsAdded) != 0 {
		t.Fatalf("not idempotent: %d %s", w.Code, w.Body.String())
	}
	if pm.GetServer(device) != srv {
		t.Fatal("existing server replaced")
	}
	body.Ports[0].Baudrate = 19200
	w = requestJSON(t, handler, "POST", "/api/reload", body)
	if w.Code != 400 || pm.GetServer(device) != srv || srv.Session().Baudrate() != 9600 {
		t.Fatalf("existing port modification accepted: %d %s", w.Code, w.Body.String())
	}
}

func TestReloadRejectsInvalidBatchBeforeStartingPorts(t *testing.T) {
	gw, runtime, pm := reloadGateway(t)
	device, _ := availableCOM(t, runtime.Config().SSH.BasePort)
	body := core.Additions{
		Ports:          []config.PortConfig{{Device: device}},
		ReverseTunnels: []config.ReverseTunnelConfig{{Name: "invalid", Host: "127.0.0.1", Kind: "invalid"}},
	}
	w := requestJSON(t, gw.Handler(), "POST", "/api/reload", body)
	if w.Code != 400 || pm.GetServer(device) != nil || len(runtime.Config().Ports) != 0 {
		t.Fatalf("invalid batch had side effects: %d %s", w.Code, w.Body.String())
	}
}

func TestReloadRollsBackPortsOnListenFailure(t *testing.T) {
	gw, runtime, pm := reloadGateway(t)
	first, _ := availableCOM(t, runtime.Config().SSH.BasePort)
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	second := fmt.Sprintf("COM%d", ln.Addr().(*net.TCPAddr).Port-runtime.Config().SSH.BasePort)
	body := core.Additions{Ports: []config.PortConfig{{Device: first}, {Device: second}}}
	w := requestJSON(t, gw.Handler(), "POST", "/api/reload", body)
	if w.Code != 500 || pm.GetServer(first) != nil || pm.GetServer(second) != nil || len(runtime.Config().Ports) != 0 {
		t.Fatalf("failed startup not rolled back: %d %s", w.Code, w.Body.String())
	}
}

func TestReloadFileAndNoPersistence(t *testing.T) {
	gw, runtime, pm := reloadGateway(t)
	device, _ := availableCOM(t, runtime.Config().SSH.BasePort)
	path := filepath.Join(t.TempDir(), "reload.yaml")
	data := []byte(fmt.Sprintf("ports:\n  - device: %s\n    baudrate: 57600\n", device))
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	gw.configPath = path
	w := requestJSON(t, gw.Handler(), "POST", "/api/reload", nil)
	if w.Code != 202 || pm.GetServer(device) == nil {
		t.Fatalf("file reload failed: %d %s", w.Code, w.Body.String())
	}
	another, _ := availableCOM(t, runtime.Config().SSH.BasePort)
	w = requestJSON(t, gw.Handler(), "POST", "/api/reload", core.Additions{Ports: []config.PortConfig{{Device: another}}})
	if w.Code != 202 {
		t.Fatalf("JSON reload failed: %d %s", w.Code, w.Body.String())
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, data) {
		t.Fatal("reload unexpectedly changed YAML")
	}
	w = requestJSON(t, gw.Handler(), "POST", "/api/reload", nil)
	if w.Code != 202 || pm.GetServer(another) == nil {
		t.Fatal("omitted mapping removed by file reload")
	}
}

func TestReloadInputValidationAndMethods(t *testing.T) {
	gw, _, _ := reloadGateway(t)
	handler := gw.Handler()
	for _, body := range []string{"null", "[]", `{"unknown":1}`, `{} {}`, `{"ports":[{"device":"COM-1"}]}`, `{"reverse_tunnels":[{"host":"127.0.0.1","remote_port":9001,"local_port":22}]}`} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("POST", "/api/reload", bytes.NewBufferString(body)))
		if w.Code != 400 {
			t.Errorf("body %q: %d %s", body, w.Code, w.Body.String())
		}
	}
	w := requestJSON(t, handler, "POST", "/api/reload", nil)
	if w.Code != 400 {
		t.Fatal("empty body without config path accepted")
	}
	for _, path := range []string{"/api/reload", "/api/tunnels"} {
		w := requestJSON(t, handler, "DELETE", path, nil)
		if w.Code != 405 {
			t.Errorf("%s accepted DELETE", path)
		}
	}
}

func TestPutConfigAppliesAdditionsAndRejectsGlobalChanges(t *testing.T) {
	gw, runtime, pm := reloadGateway(t)
	device, _ := availableCOM(t, runtime.Config().SSH.BasePort)
	cfg := runtime.Config()
	cfg.Ports = []config.PortConfig{{Device: device, Baudrate: 38400}}
	w := requestJSON(t, gw.Handler(), "PUT", "/api/config", cfg)
	if w.Code != 200 || pm.GetServer(device) == nil {
		t.Fatalf("PUT did not apply new port: %d %s", w.Code, w.Body.String())
	}
	cfg.SSH.BasePort++
	w = requestJSON(t, gw.Handler(), "PUT", "/api/config", cfg)
	if w.Code != 400 || runtime.Config().SSH.BasePort == cfg.SSH.BasePort {
		t.Fatalf("global change accepted: %d %s", w.Code, w.Body.String())
	}
}

func TestConcurrentReloadConfigAndMappings(t *testing.T) {
	gw, runtime, _ := reloadGateway(t)
	device, _ := availableCOM(t, runtime.Config().SSH.BasePort)
	body, err := json.Marshal(core.Additions{Ports: []config.PortConfig{{Device: device}}})
	if err != nil {
		t.Fatal(err)
	}
	handler := gw.Handler()
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 8; j++ {
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, httptest.NewRequest("POST", "/api/reload", bytes.NewReader(body)))
				if w.Code != 202 {
					t.Errorf("concurrent reload: %d %s", w.Code, w.Body.String())
				}
				for _, path := range []string{"/api/config", "/api/mappings", "/api/tunnels"} {
					w = httptest.NewRecorder()
					handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
					if w.Code != 200 {
						t.Errorf("GET %s: %d", path, w.Code)
					}
				}
			}
		}()
	}
	wg.Wait()
}

func TestReloadYAMLDefaultsUseLiveHTTPPort(t *testing.T) {
	gw, runtime, _ := reloadGateway(t)
	path := filepath.Join(t.TempDir(), "reload.yaml")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	data := []byte(fmt.Sprintf("gateway: {http_port: 18081}\nreverse_tunnel:\n  host: 127.0.0.1\n  port: %d\n  password: test\n  remote_port: 15002\n", port))
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	gw.configPath = path
	w := requestJSON(t, gw.Handler(), "POST", "/api/reload", nil)
	if w.Code != 202 {
		t.Fatalf("file reload: %d %s", w.Code, w.Body.String())
	}
	status := runtime.Tunnels()
	if len(status) != 1 || len(status[0].Forwards) != 1 || status[0].Forwards[0].TargetPort != runtime.Config().Gateway.HTTPPort {
		t.Fatalf("new YAML tunnel incorrectly used disk HTTP defaults: %+v", status)
	}
}
