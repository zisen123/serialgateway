package main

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
	"strings"
	"sync"
	"testing"
)

// fakeGateway mimics the SerialGateway HTTP API used by sgw.
type fakeGateway struct {
	mu          sync.Mutex
	writes      []string
	execCmds    map[string][]string
	execQueries map[string][]url.Values
	failDevices map[string]bool
}

func newFakeGateway() *fakeGateway {
	return &fakeGateway{
		execCmds:    map[string][]string{},
		execQueries: map[string][]url.Values{},
		failDevices: map[string]bool{},
	}
}

func (f *fakeGateway) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/ports", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"ports": []map[string]any{
			{"device": "COM3", "description": "USB Serial", "hwid": "USB\\VID", "baudrate": 115200, "ssh_port": 2203, "status": "active"},
		}})
	})
	mux.HandleFunc("/api/mappings", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"mappings": []map[string]any{
			{"serial_port": "COM3", "ssh_port": 2203, "baudrate": 115200, "connected": true, "status": "active", "connections": 0},
			{"serial_port": "COM9", "ssh_port": 2209, "baudrate": 115200, "connected": true, "status": "active", "connections": 0},
		}})
	})
	mux.HandleFunc("/api/mappings/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/mappings/")
		parts := strings.Split(rest, "/")
		device := parts[0]
		if len(parts) == 1 {
			writeTestJSON(w, map[string]any{"serial_port": device, "ssh_port": 2203, "connected": true})
			return
		}
		switch parts[1] {
		case "tail":
			_, _ = w.Write([]byte("alpha\nbeta"))
		case "log":
			writeTestJSON(w, map[string]any{"device": device, "format": "text", "content": "line1\nline2", "bytes": 11})
		case "write":
			var req struct {
				Data string `json:"data"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			f.mu.Lock()
			f.writes = append(f.writes, req.Data)
			f.mu.Unlock()
			writeTestJSON(w, map[string]any{"sent": req.Data, "output": "ok"})
		case "exec":
			f.handleExec(w, r, device)
		default:
			http.NotFound(w, r)
		}
	})
	return mux
}

func (f *fakeGateway) handleExec(w http.ResponseWriter, r *http.Request, device string) {
	cmd := r.URL.Query().Get("cmd")
	f.mu.Lock()
	f.execCmds[device] = append(f.execCmds[device], cmd)
	f.execQueries[device] = append(f.execQueries[device], r.URL.Query())
	fail := f.failDevices[device]
	f.mu.Unlock()

	if fail {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"device failure"}`))
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "data: hello\n")
	fmt.Fprint(w, "data: world\n\n")
	fmt.Fprint(w, "event: done\ndata: {\"reason\":\"silence\"}\n\n")
}

func writeTestJSON(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func writeSGWConfig(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func singleServerConfig(t *testing.T, dir, serverURL string) string {
	t.Helper()
	return writeSGWConfig(t, dir, fmt.Sprintf(`servers:
  - name: office
    url: %s
aliases:
  board: office/COM3
`, serverURL))
}

func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestIntegrationPortsJSON(t *testing.T) {
	fake := newFakeGateway()
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "--json", "ports", "office")
	if code != ExitOK {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
	var envelope struct {
		OK     bool   `json:"ok"`
		Server string `json:"server"`
		Data   struct {
			Ports []PortInfo `json:"ports"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatalf("unmarshal: %v (output %q)", err, stdout)
	}
	if !envelope.OK || envelope.Server != "office" {
		t.Fatalf("envelope = %+v", envelope)
	}
	if len(envelope.Data.Ports) != 1 || envelope.Data.Ports[0].Device != "COM3" || envelope.Data.Ports[0].SSHPort != 2203 {
		t.Fatalf("ports = %+v", envelope.Data.Ports)
	}
}

func TestIntegrationMappingsText(t *testing.T) {
	fake := newFakeGateway()
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "mappings")
	if code != ExitOK {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
	for _, want := range []string{"COM3", "2203", "active", "true"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("output %q missing %q", stdout, want)
		}
	}
}

func TestIntegrationExecSingleJSON(t *testing.T) {
	fake := newFakeGateway()
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "--json", "--silence-timeout", "1.5", "--max-duration", "2.5", "exec", "office/COM3", "echo", "hi")
	if code != ExitOK {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
	var envelope struct {
		OK     bool   `json:"ok"`
		Server string `json:"server"`
		Device string `json:"device"`
		Target string `json:"target"`
		Data   struct {
			Lines  []string `json:"lines"`
			Reason string   `json:"reason"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatalf("unmarshal: %v (%q)", err, stdout)
	}
	if !envelope.OK || envelope.Server != "office" || envelope.Device != "COM3" || envelope.Target != "office/COM3" {
		t.Fatalf("envelope = %+v", envelope)
	}
	if strings.Join(envelope.Data.Lines, ",") != "hello,world" {
		t.Fatalf("lines = %v", envelope.Data.Lines)
	}
	if envelope.Data.Reason != "silence" {
		t.Fatalf("reason = %q", envelope.Data.Reason)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.execCmds["COM3"]) != 1 || fake.execCmds["COM3"][0] != "echo hi\n" {
		t.Fatalf("cmd sent = %q, want newline-appended", fake.execCmds["COM3"])
	}
	query := fake.execQueries["COM3"][0]
	if query.Get("silence_timeout") != "1.5" || query.Get("max_duration") != "2.5" {
		t.Fatalf("query = %v", query)
	}
}

func TestIntegrationExecTextAndDoubleDash(t *testing.T) {
	fake := newFakeGateway()
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "exec", "COM3", "--", "uname", "-a")
	if code != ExitOK {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
	if stdout != "hello\nworld\n" {
		t.Fatalf("stdout = %q", stdout)
	}
	if !strings.Contains(stderr, "finished (silence)") {
		t.Fatalf("stderr = %q", stderr)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if got := fake.execCmds["COM3"][0]; got != "uname -a\n" {
		t.Fatalf("cmd = %q", got)
	}
}

func TestIntegrationExecRemoteError(t *testing.T) {
	fake := newFakeGateway()
	fake.failDevices["COM9"] = true
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "--json", "exec", "office/COM9", "echo")
	if code != ExitRemote {
		t.Fatalf("code = %d, want %d (stderr %s)", code, ExitRemote, stderr)
	}
	var envelope struct {
		OK    bool     `json:"ok"`
		Error CLIError `json:"error"`
	}
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatalf("unmarshal: %v (%q)", err, stdout)
	}
	if envelope.OK || envelope.Error.Code != ExitRemote || !strings.Contains(envelope.Error.Message, "device failure") {
		t.Fatalf("envelope = %+v", envelope)
	}
}

func TestIntegrationExecConnectError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	cfg := singleServerConfig(t, t.TempDir(), "http://"+address)

	code, stdout, stderr := runCLI(t, "--config", cfg, "--json", "exec", "COM3", "echo")
	if code != ExitConnect {
		t.Fatalf("code = %d, want %d (stderr %s)", code, ExitConnect, stderr)
	}
	if !strings.Contains(stdout, `"code":3`) {
		t.Fatalf("stdout = %q", stdout)
	}
}

func TestIntegrationExecMultiPartialJSON(t *testing.T) {
	fake := newFakeGateway()
	fake.failDevices["COM9"] = true
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "--json", "exec", "--device", "COM3", "--device", "COM9", "echo", "hi")
	if code != ExitPartial {
		t.Fatalf("code = %d, want %d (stderr %s)", code, ExitPartial, stderr)
	}
	lines := nonEmptyLines(stdout)
	if len(lines) != 2 {
		t.Fatalf("got %d NDJSON records: %q", len(lines), stdout)
	}
	var first, second Envelope
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("first record: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("second record: %v", err)
	}
	if first.Server != "office" || first.Device != "COM3" || !first.OK {
		t.Fatalf("first = %+v", first)
	}
	if second.Device != "COM9" || second.OK || second.Error == nil || second.Error.Code != ExitRemote {
		t.Fatalf("second = %+v", second)
	}
}

func TestIntegrationExecMultiTextNDJSON(t *testing.T) {
	fake := newFakeGateway()
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, _, _ := runCLI(t, "--config", cfg, "exec", "--device", "COM3", "--target", "", "echo")
	// --target together with --device must be rejected instead of guessing.
	if code != ExitUsage {
		t.Fatalf("mixed target flags code = %d, want usage error", code)
	}

	code, stdout, stderr := runCLI(t, "--config", cfg, "exec", "--device", "COM3", "--device", "COM9", "echo", "hi")
	if code != ExitOK {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
	for _, want := range []string{`"server":"office"`, `"device":"COM3"`, `"line":"hello"`, `"ok":true`} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("NDJSON %q missing %q", stdout, want)
		}
	}
}

func TestIntegrationWrite(t *testing.T) {
	fake := newFakeGateway()
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "write", "COM3", "hello", "world")
	if code != ExitOK {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
	if stdout != "已写入 11 字节 → office/COM3\n" {
		t.Fatalf("stdout = %q", stdout)
	}
	fake.mu.Lock()
	if len(fake.writes) != 1 || fake.writes[0] != "hello world" {
		fake.mu.Unlock()
		t.Fatalf("writes = %v", fake.writes)
	}
	fake.mu.Unlock()

	code, _, stderr = runCLI(t, "--config", cfg, "write", "--device", "COM3", "ping")
	if code != ExitOK {
		t.Fatalf("device flag write code = %d, stderr = %s", code, stderr)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.writes[1] != "ping" {
		t.Fatalf("writes = %v", fake.writes)
	}
}

func TestIntegrationTailAndLog(t *testing.T) {
	fake := newFakeGateway()
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "--json", "tail", "--lines", "5", "COM3")
	if code != ExitOK {
		t.Fatalf("tail code = %d, stderr = %s", code, stderr)
	}
	var tail struct {
		OK   bool `json:"ok"`
		Data struct {
			Lines []string `json:"lines"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &tail); err != nil {
		t.Fatalf("unmarshal tail: %v", err)
	}
	if strings.Join(tail.Data.Lines, ",") != "alpha,beta" {
		t.Fatalf("tail lines = %v", tail.Data.Lines)
	}

	code, stdout, stderr = runCLI(t, "--config", cfg, "log", "COM3")
	if code != ExitOK {
		t.Fatalf("log code = %d, stderr = %s", code, stderr)
	}
	if stdout != "line1\nline2\n" {
		t.Fatalf("log stdout = %q", stdout)
	}

	code, stdout, stderr = runCLI(t, "--config", cfg, "--json", "log", "COM3")
	if code != ExitOK {
		t.Fatalf("log json code = %d, stderr = %s", code, stderr)
	}
	var logEnvelope struct {
		Data LogRecord `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &logEnvelope); err != nil {
		t.Fatalf("unmarshal log: %v", err)
	}
	if logEnvelope.Data.Content != "line1\nline2" {
		t.Fatalf("data = %+v", logEnvelope.Data)
	}
}

func TestIntegrationAlias(t *testing.T) {
	fake := newFakeGateway()
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "--json", "tail", "board")
	if code != ExitOK {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
	var envelope struct {
		Server string `json:"server"`
		Device string `json:"device"`
	}
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if envelope.Server != "office" || envelope.Device != "COM3" {
		t.Fatalf("envelope = %+v", envelope)
	}
}

func TestIntegrationSSH(t *testing.T) {
	fake := newFakeGateway()
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	oldRunSSH := runSSH
	defer func() { runSSH = oldRunSSH }()
	var gotArgs []string
	runSSH = func(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		gotArgs = append([]string{}, args...)
		return nil
	}

	code, stdout, stderr := runCLI(t, "--config", cfg, "--json", "ssh", "--user", "root", "COM3")
	if code != ExitOK {
		t.Fatalf("code = %d, stderr = %s", code, stderr)
	}
	want := []string{"-p", "2203", "root@127.0.0.1"}
	if strings.Join(gotArgs, " ") != strings.Join(want, " ") {
		t.Fatalf("ssh args = %v, want %v", gotArgs, want)
	}
	if !strings.Contains(stdout, `"ssh_port":2203`) {
		t.Fatalf("stdout = %q", stdout)
	}
}

func TestIntegrationSSHMissingDevice(t *testing.T) {
	fake := newFakeGateway()
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, _, stderr := runCLI(t, "--config", cfg, "ssh", "COM1")
	if code != ExitRemote {
		t.Fatalf("code = %d, want %d (stderr %s)", code, ExitRemote, stderr)
	}
	if !strings.Contains(stderr, "未在 server") {
		t.Fatalf("stderr = %q", stderr)
	}
}

func TestIntegrationMultipleServersNoDefault(t *testing.T) {
	fake := newFakeGateway()
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()
	dir := t.TempDir()
	cfg := writeSGWConfig(t, dir, fmt.Sprintf(`servers:
  - name: office
    url: %s
  - name: lab
    url: %s
`, srv.URL, srv.URL))

	code, _, stderr := runCLI(t, "--config", cfg, "ports")
	if code != ExitUsage {
		t.Fatalf("code = %d, want %d", code, ExitUsage)
	}
	for _, want := range []string{"office", "lab", "default"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr %q missing %q", stderr, want)
		}
	}

	code, _, stderr = runCLI(t, "--config", cfg, "--server", "office", "ports")
	if code != ExitOK {
		t.Fatalf("explicit server code = %d, stderr = %s", code, stderr)
	}
}

func TestIntegrationUsageErrors(t *testing.T) {
	dir := t.TempDir()
	cfg := singleServerConfig(t, dir, "http://127.0.0.1:1")

	if code, _, _ := runCLI(t, "--config", cfg, "nope"); code != ExitUsage {
		t.Fatalf("unknown command code = %d", code)
	}
	if code, _, _ := runCLI(t, "--config", cfg, "--bogus", "ports"); code != ExitUsage {
		t.Fatalf("unknown flag code = %d", code)
	}
	if code, _, _ := runCLI(t, "--config", cfg, "exec", "COM3"); code != ExitUsage {
		t.Fatalf("missing command code = %d", code)
	}
	if code, _, _ := runCLI(t, "--config", cfg, "ports", "a", "b"); code != ExitUsage {
		t.Fatalf("extra positional code = %d", code)
	}
}

func nonEmptyLines(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}
