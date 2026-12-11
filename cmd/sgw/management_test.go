package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// mgmtRequest records one HTTP request seen by the fake gateway.
type mgmtRequest struct {
	Method string
	Path   string
	Body   []byte
}

// mgmtRecorder captures every request so tests can assert the exact wire
// contract (method, path, raw body) instead of relying on output only.
type mgmtRecorder struct {
	mu   sync.Mutex
	reqs []mgmtRequest
}

func (r *mgmtRecorder) wrap(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.reqs = append(r.reqs, mgmtRequest{Method: req.Method, Path: req.URL.Path, Body: body})
		r.mu.Unlock()
		req.Body = io.NopCloser(strings.NewReader(string(body)))
		next(w, req)
	}
}

func (r *mgmtRecorder) list() []mgmtRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]mgmtRequest(nil), r.reqs...)
}

func (r *mgmtRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

func mgmtJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func requireExit(t *testing.T, got, want int, stdout, stderr string) {
	t.Helper()
	if got != want {
		t.Fatalf("exit code = %d, want %d (stdout %q, stderr %q)", got, want, stdout, stderr)
	}
}

func requireContains(t *testing.T, what, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Fatalf("%s %q missing %q", what, text, want)
		}
	}
}

// ---- reload -------------------------------------------------------------

func TestReloadRequestBodies(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantBody string
	}{
		{"no data sends empty body", nil, ""},
		{"empty object sends braces", []string{"--data", "{}"}, "{}"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := &mgmtRecorder{}
			mux := http.NewServeMux()
			mux.HandleFunc("/api/reload", rec.wrap(func(w http.ResponseWriter, r *http.Request) {
				mgmtJSON(w, http.StatusOK, map[string]any{
					"ports_added":   []string{},
					"tunnels_added": []string{},
					"state":         "ok",
				})
			}))
			srv := httptest.NewServer(mux)
			defer srv.Close()
			cfg := singleServerConfig(t, t.TempDir(), srv.URL)

			args := append([]string{"--config", cfg, "reload"}, tc.args...)
			code, stdout, stderr := runCLI(t, args...)
			requireExit(t, code, ExitOK, stdout, stderr)

			reqs := rec.list()
			if len(reqs) != 1 {
				t.Fatalf("requests = %+v, want exactly 1", reqs)
			}
			if reqs[0].Method != http.MethodPost || reqs[0].Path != "/api/reload" {
				t.Fatalf("request = %s %s, want POST /api/reload", reqs[0].Method, reqs[0].Path)
			}
			if string(reqs[0].Body) != tc.wantBody {
				t.Fatalf("body = %q, want %q", reqs[0].Body, tc.wantBody)
			}
		})
	}
}

func TestReloadRejectsInvalidDataBeforeSending(t *testing.T) {
	dir := t.TempDir()
	dataFile := writeTestFile(t, dir, "reload.json", `{"ports":[]}`)

	rec := &mgmtRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusOK, map[string]any{"state": "ok"})
	})))
	defer srv.Close()
	cfg := singleServerConfig(t, dir, srv.URL)

	tests := []struct {
		name string
		args []string
	}{
		{"file and data are mutually exclusive", []string{"--file", dataFile, "--data", "{}"}},
		{"non-object json", []string{"--data", "[1]"}},
		{"invalid json", []string{"--data", "{"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--config", cfg, "reload"}, tc.args...)
			code, stdout, stderr := runCLI(t, args...)
			requireExit(t, code, ExitUsage, stdout, stderr)
		})
	}
	if got := rec.count(); got != 0 {
		t.Fatalf("sent %d request(s), want none: %+v", got, rec.list())
	}
}

func TestReloadAcceptedTextOutput(t *testing.T) {
	rec := &mgmtRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusAccepted, map[string]any{
			"ports_added":   []string{"COM7"},
			"tunnels_added": []string{"serial_ssh_tunnel"},
			"state":         "accepted",
		})
	})))
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "reload")
	requireExit(t, code, ExitOK, stdout, stderr)
	requireContains(t, "stdout", stdout,
		"ports_added: COM7",
		"tunnels_added: serial_ssh_tunnel",
		"state: accepted",
		"仅表示后台请求已登记",
		"不表示隧道已连接",
		"sgw tunnels",
	)
}

func TestReloadJSONReturnsRawResponse(t *testing.T) {
	payload := map[string]any{
		"ports_added":   []string{"COM7"},
		"tunnels_added": []string{"serial_ssh_tunnel"},
		"state":         "accepted",
	}
	rec := &mgmtRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusAccepted, payload)
	})))
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "--json", "reload")
	requireExit(t, code, ExitOK, stdout, stderr)

	var env struct {
		OK   bool            `json:"ok"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v (%q)", err, stdout)
	}
	if !env.OK {
		t.Fatalf("envelope not ok: %q", stdout)
	}
	var got map[string]any
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatalf("data is not a raw JSON object: %v (%s)", err, env.Data)
	}
	if got["state"] != "accepted" {
		t.Fatalf("state = %v, want accepted (data %s)", got["state"], env.Data)
	}
	ports, _ := got["ports_added"].([]any)
	if len(ports) != 1 || ports[0] != "COM7" {
		t.Fatalf("ports_added = %v", got["ports_added"])
	}
}

func TestReloadRemoteError(t *testing.T) {
	rec := &mgmtRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusInternalServerError, map[string]string{"error": "boom"})
	})))
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "reload")
	requireExit(t, code, ExitRemote, stdout, stderr)
	requireContains(t, "stderr", stderr, "boom", "500")
}

// ---- mapping add --------------------------------------------------------

func TestMappingAddReloadBody(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantBody string
	}{
		{"default omits baudrate", []string{"mapping", "add", "COM3"}, `{"ports":[{"device":"COM3"}]}`},
		{"baudrate included", []string{"mapping", "add", "COM3", "--baudrate", "115200"}, `{"ports":[{"baudrate":115200,"device":"COM3"}]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := &mgmtRecorder{}
			mux := http.NewServeMux()
			mux.HandleFunc("/api/reload", rec.wrap(func(w http.ResponseWriter, r *http.Request) {
				mgmtJSON(w, http.StatusAccepted, map[string]any{"ports_added": []string{"COM3"}, "state": "accepted"})
			}))
			mux.HandleFunc("/api/mappings/", rec.wrap(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					http.NotFound(w, r)
					return
				}
				mgmtJSON(w, http.StatusOK, map[string]any{"serial_port": "COM3", "ssh_port": 2203, "connected": true})
			}))
			srv := httptest.NewServer(mux)
			defer srv.Close()
			cfg := singleServerConfig(t, t.TempDir(), srv.URL)

			args := append([]string{"--config", cfg}, tc.args...)
			code, stdout, stderr := runCLI(t, args...)
			requireExit(t, code, ExitOK, stdout, stderr)
			requireContains(t, "stdout", stdout, "office/COM3", "ssh_port=2203", "热加载已接受")

			reqs := rec.list()
			if len(reqs) != 2 {
				t.Fatalf("requests = %+v, want reload then mapping lookup", reqs)
			}
			if reqs[0].Method != http.MethodPost || reqs[0].Path != "/api/reload" {
				t.Fatalf("first request = %s %s", reqs[0].Method, reqs[0].Path)
			}
			if string(reqs[0].Body) != tc.wantBody {
				t.Fatalf("reload body = %q, want %q", reqs[0].Body, tc.wantBody)
			}
			if reqs[1].Method != http.MethodGet || reqs[1].Path != "/api/mappings/COM3" {
				t.Fatalf("second request = %s %s", reqs[1].Method, reqs[1].Path)
			}
		})
	}
}

func TestMappingAddLookupFailureStillSucceeds(t *testing.T) {
	rec := &mgmtRecorder{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/reload", rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusAccepted, map[string]any{"ports_added": []string{"COM3"}})
	}))
	mux.HandleFunc("/api/mappings/", rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusInternalServerError, map[string]string{"error": "lookup failed"})
	}))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "mapping", "add", "COM3")
	requireExit(t, code, ExitOK, stdout, stderr)
	requireContains(t, "stderr", stderr, "热加载已接受", "获取 ssh_port 失败", "核实")
	requireContains(t, "stdout", stdout, "ssh_port 未知")
}

func TestMappingAddTemporary(t *testing.T) {
	rec := &mgmtRecorder{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/reload", rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusOK, map[string]any{"state": "unexpected"})
	}))
	mux.HandleFunc("/api/mappings", rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusCreated, map[string]any{"serial_port": "COM3", "ssh_port": 2209})
	}))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "mapping", "add", "COM3", "--temporary")
	requireExit(t, code, ExitOK, stdout, stderr)
	requireContains(t, "stdout", stdout, "ssh_port=2209", "临时映射", "office/COM3")

	reqs := rec.list()
	if len(reqs) != 1 {
		t.Fatalf("requests = %+v, want only POST /api/mappings", reqs)
	}
	if reqs[0].Method != http.MethodPost || reqs[0].Path != "/api/mappings" {
		t.Fatalf("request = %s %s", reqs[0].Method, reqs[0].Path)
	}
	if string(reqs[0].Body) != `{"device":"COM3"}` {
		t.Fatalf("body = %q", reqs[0].Body)
	}
}

func TestMappingAddTemporaryAndBaudrateConflict(t *testing.T) {
	rec := &mgmtRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusOK, map[string]any{})
	})))
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "mapping", "add", "COM3", "--temporary", "--baudrate", "115200")
	requireExit(t, code, ExitUsage, stdout, stderr)
	requireContains(t, "stderr", stderr, "互斥")
	if got := rec.count(); got != 0 {
		t.Fatalf("sent %d request(s), want none", got)
	}
}

func TestMappingAddTemporaryConflictIsRemoteError(t *testing.T) {
	rec := &mgmtRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusConflict, map[string]string{"error": "mapping already exists"})
	})))
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "mapping", "add", "COM3", "--temporary")
	requireExit(t, code, ExitRemote, stdout, stderr)
	requireContains(t, "stderr", stderr, "409", "mapping already exists")
}

// ---- mapping rm ---------------------------------------------------------

func TestMappingRemoveRequiresYes(t *testing.T) {
	rec := &mgmtRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusOK, map[string]any{"removed": "COM3"})
	})))
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "mapping", "rm", "COM3")
	requireExit(t, code, ExitUsage, stdout, stderr)
	requireContains(t, "stderr", stderr, "--yes", "不修改启动 YAML")
	if got := rec.count(); got != 0 {
		t.Fatalf("sent %d request(s) without --yes", got)
	}
}

func TestMappingRemoveSuccess(t *testing.T) {
	rec := &mgmtRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusOK, map[string]any{"removed": "COM3"})
	})))
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "mapping", "rm", "COM3", "--yes")
	requireExit(t, code, ExitOK, stdout, stderr)
	requireContains(t, "stdout", stdout, "office/COM3 已删除")
	requireContains(t, "stderr", stderr, "serial_ssh")

	reqs := rec.list()
	if len(reqs) != 1 {
		t.Fatalf("requests = %+v, want exactly 1", reqs)
	}
	if reqs[0].Method != http.MethodDelete || reqs[0].Path != "/api/mappings/COM3" {
		t.Fatalf("request = %s %s", reqs[0].Method, reqs[0].Path)
	}
}

func TestMappingRemoveNotFound(t *testing.T) {
	rec := &mgmtRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusNotFound, map[string]string{"error": "mapping not found"})
	})))
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "mapping", "rm", "COM3", "--yes")
	requireExit(t, code, ExitRemote, stdout, stderr)
	requireContains(t, "stderr", stderr, "404", "mapping not found")
}

// ---- tunnels ------------------------------------------------------------

func tunnelsPayload() map[string]any {
	return map[string]any{
		"tunnels": []map[string]any{
			{
				"name":         "serial_ssh_tunnel",
				"kind":         "serial_ssh",
				"state":        "connected",
				"bind_address": "127.0.0.1",
				"local_port":   0,
				"forwards": []map[string]any{
					{"label": "COM3", "remote_port": 2203, "target_host": "127.0.0.1", "target_port": 2203},
				},
			},
		},
	}
}

func TestTunnelsText(t *testing.T) {
	rec := &mgmtRecorder{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tunnels", rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusOK, tunnelsPayload())
	}))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "tunnels")
	requireExit(t, code, ExitOK, stdout, stderr)
	requireContains(t, "stdout", stdout,
		"NAME", "KIND", "STATE", "FORWARDS",
		"serial_ssh_tunnel", "serial_ssh", "connected", "2203",
	)
	reqs := rec.list()
	if len(reqs) != 1 || reqs[0].Method != http.MethodGet || reqs[0].Path != "/api/tunnels" {
		t.Fatalf("requests = %+v", reqs)
	}
}

func TestTunnelsJSON(t *testing.T) {
	rec := &mgmtRecorder{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tunnels", rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusOK, tunnelsPayload())
	}))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "--json", "tunnels")
	requireExit(t, code, ExitOK, stdout, stderr)

	var env struct {
		OK   bool            `json:"ok"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v (%q)", err, stdout)
	}
	if !env.OK {
		t.Fatalf("envelope not ok: %q", stdout)
	}
	var got struct {
		Tunnels []struct {
			Name  string `json:"name"`
			Kind  string `json:"kind"`
			State string `json:"state"`
		} `json:"tunnels"`
	}
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatalf("data is not the raw tunnels response: %v (%s)", err, env.Data)
	}
	if len(got.Tunnels) != 1 || got.Tunnels[0].Name != "serial_ssh_tunnel" || got.Tunnels[0].State != "connected" {
		t.Fatalf("tunnels = %+v", got.Tunnels)
	}
}

// ---- tunnel rm ----------------------------------------------------------

func TestTunnelRemoveRequiresYes(t *testing.T) {
	rec := &mgmtRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusOK, map[string]any{"removed": "gateway"})
	})))
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "tunnel", "rm", "gateway")
	requireExit(t, code, ExitUsage, stdout, stderr)
	requireContains(t, "stderr", stderr, "--yes", "不修改启动 YAML")
	if got := rec.count(); got != 0 {
		t.Fatalf("sent %d request(s) without --yes", got)
	}
}

func TestTunnelRemoveSuccess(t *testing.T) {
	rec := &mgmtRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusOK, map[string]any{"removed": "gateway"})
	})))
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "tunnel", "rm", "gateway", "--yes")
	requireExit(t, code, ExitOK, stdout, stderr)
	requireContains(t, "stdout", stdout, "隧道 gateway 已删除")
	requireContains(t, "stderr", stderr, "不修改启动 YAML")

	reqs := rec.list()
	if len(reqs) != 1 {
		t.Fatalf("requests = %+v, want exactly 1", reqs)
	}
	if reqs[0].Method != http.MethodDelete || reqs[0].Path != "/api/tunnels/gateway" {
		t.Fatalf("request = %s %s", reqs[0].Method, reqs[0].Path)
	}
}

func TestTunnelRemoveNotFound(t *testing.T) {
	rec := &mgmtRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.wrap(func(w http.ResponseWriter, r *http.Request) {
		mgmtJSON(w, http.StatusNotFound, map[string]string{"error": "tunnel not found"})
	})))
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "tunnel", "rm", "gateway", "--yes")
	requireExit(t, code, ExitRemote, stdout, stderr)
	requireContains(t, "stderr", stderr, "404", "tunnel not found")
}

func TestTunnelRemoveConnectionInterrupted(t *testing.T) {
	// A listener that accepts and immediately closes simulates the management
	// connection dropping while the tunnel delete is in flight.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	cfg := singleServerConfig(t, t.TempDir(), "http://"+listener.Addr().String())

	code, stdout, stderr := runCLI(t, "--config", cfg, "tunnel", "rm", "gateway", "--yes")
	requireExit(t, code, ExitConnect, stdout, stderr)
	requireContains(t, "stderr", stderr, "核实")
}

// ---- flag scoping -------------------------------------------------------

func TestManagementFlagScoping(t *testing.T) {
	cfg := singleServerConfig(t, t.TempDir(), "http://127.0.0.1:1")
	tests := []struct {
		name string
		args []string
	}{
		{"exec rejects --yes", []string{"exec", "COM3", "echo", "--yes"}},
		{"write rejects --baudrate", []string{"write", "COM3", "--baudrate", "115200", "hi"}},
		{"reload rejects --newline", []string{"reload", "--newline"}},
		{"mapping add rejects --yes", []string{"mapping", "add", "COM3", "--yes"}},
		{"tunnels rejects --temporary", []string{"tunnels", "--temporary"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--config", cfg}, tc.args...)
			code, stdout, stderr := runCLI(t, args...)
			requireExit(t, code, ExitUsage, stdout, stderr)
		})
	}
}
