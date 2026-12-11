package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// writeCapture records the data payloads the fake gateway received.
type writeCapture struct {
	mu   sync.Mutex
	data []string
}

func (c *writeCapture) handler(output string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/write") {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Data string `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		c.mu.Lock()
		c.data = append(c.data, req.Data)
		c.mu.Unlock()
		writeTestJSON(w, map[string]any{"sent": req.Data, "output": output})
	})
}

func (c *writeCapture) payloads() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.data...)
}

func (c *writeCapture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.data)
}

func newWriteServer(t *testing.T, output string) (*httptest.Server, *writeCapture) {
	t.Helper()
	capture := &writeCapture{}
	srv := httptest.NewServer(capture.handler(output))
	t.Cleanup(srv.Close)
	return srv, capture
}

func TestWriteDefaultTextAndNewline(t *testing.T) {
	srv, capture := newWriteServer(t, "ok")
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "write", "COM3", "hello")
	requireExit(t, code, ExitOK, stdout, stderr)
	requireContains(t, "stdout", stdout, "已写入")

	code, stdout, stderr = runCLI(t, "--config", cfg, "write", "COM3", "hello", "--newline")
	requireExit(t, code, ExitOK, stdout, stderr)

	payloads := capture.payloads()
	if len(payloads) != 2 {
		t.Fatalf("payloads = %q, want 2 writes", payloads)
	}
	if payloads[0] != "hello" {
		t.Fatalf("default payload = %q, want no trailing newline", payloads[0])
	}
	if payloads[1] != "hello\n" {
		t.Fatalf("--newline payload = %q, want trailing newline", payloads[1])
	}
}

func TestWriteEscapes(t *testing.T) {
	srv, capture := newWriteServer(t, "ok")
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	// \x03 becomes the ETX byte, \n becomes LF, and the text stays valid UTF-8.
	code, stdout, stderr := runCLI(t, "--config", cfg, "write", "COM3", "--escapes", `\x03A\n`)
	requireExit(t, code, ExitOK, stdout, stderr)

	payloads := capture.payloads()
	if len(payloads) != 1 {
		t.Fatalf("payloads = %q, want 1 write", payloads)
	}
	if want := "\x03A\n"; payloads[0] != want {
		t.Fatalf("payload = %q, want %q", payloads[0], want)
	}
}

func TestWriteEscapesInvalidUTF8(t *testing.T) {
	srv, capture := newWriteServer(t, "ok")
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "write", "COM3", "--escapes", `\x80`)
	requireExit(t, code, ExitUsage, stdout, stderr)
	requireContains(t, "stderr", stderr, "UTF-8")
	if got := capture.count(); got != 0 {
		t.Fatalf("sent %d write(s) despite invalid UTF-8", got)
	}
}

func TestWriteShowBuffer(t *testing.T) {
	srv, _ := newWriteServer(t, "snapshot-line\n")
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	code, stdout, stderr := runCLI(t, "--config", cfg, "write", "COM3", "hello", "--show-buffer")
	requireExit(t, code, ExitOK, stdout, stderr)
	requireContains(t, "stdout", stdout, "snapshot-line")
	requireContains(t, "stderr", stderr, "缓冲区快照")
}

func TestWriteJSONBufferSnapshot(t *testing.T) {
	srv, _ := newWriteServer(t, "snapshot-line\n")
	cfg := singleServerConfig(t, t.TempDir(), srv.URL)

	decode := func(t *testing.T, stdout string) map[string]any {
		t.Helper()
		var env struct {
			OK   bool           `json:"ok"`
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal([]byte(stdout), &env); err != nil {
			t.Fatalf("unmarshal envelope: %v (%q)", err, stdout)
		}
		if !env.OK {
			t.Fatalf("envelope not ok: %q", stdout)
		}
		return env.Data
	}

	code, stdout, stderr := runCLI(t, "--config", cfg, "--json", "write", "COM3", "hello")
	requireExit(t, code, ExitOK, stdout, stderr)
	data := decode(t, stdout)
	if data["sent"] != "hello" || data["bytes"] != float64(5) {
		t.Fatalf("data = %+v", data)
	}
	if _, ok := data["buffer_snapshot"]; ok {
		t.Fatalf("buffer_snapshot should be omitted without --show-buffer: %+v", data)
	}

	code, stdout, stderr = runCLI(t, "--config", cfg, "--json", "write", "COM3", "hello", "--show-buffer")
	requireExit(t, code, ExitOK, stdout, stderr)
	data = decode(t, stdout)
	if data["buffer_snapshot"] != "snapshot-line\n" {
		t.Fatalf("buffer_snapshot = %v, want server output", data["buffer_snapshot"])
	}
}
