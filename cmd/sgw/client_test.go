package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientStatusErrors(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		wantMsg  string
		wantHint string
	}{
		{"not found", http.StatusNotFound, `{"error":"mapping not found for COM3"}`, "mapping not found", "sgw mappings"},
		{"server error", http.StatusInternalServerError, `{"error":"boom"}`, "boom", "server"},
		{"bad request", http.StatusBadRequest, `{"error":"invalid request body"}`, "invalid request body", "help"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client := newServerClient(ServerConfig{Name: "x", URL: srv.URL}, time.Second)
			_, err := client.get(context.Background(), "/api/test", nil)
			if err == nil {
				t.Fatal("expected error")
			}
			if err.Code != ExitRemote {
				t.Fatalf("code = %d, want %d", err.Code, ExitRemote)
			}
			if !strings.Contains(err.Message, tc.wantMsg) {
				t.Fatalf("message %q missing %q", err.Message, tc.wantMsg)
			}
			if !strings.Contains(err.Hint, tc.wantHint) {
				t.Fatalf("hint %q missing %q", err.Hint, tc.wantHint)
			}
		})
	}
}

func TestClientConnectionError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	address := listener.Addr().String()
	_ = listener.Close()

	client := newServerClient(ServerConfig{Name: "dead", URL: "http://" + address}, time.Second)
	_, cerr := client.get(context.Background(), "/api/ports", nil)
	if cerr == nil || cerr.Code != ExitConnect {
		t.Fatalf("err = %+v, want connect error", cerr)
	}
}

func TestClientTimeoutError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte("late"))
	}))
	defer srv.Close()

	client := newServerClient(ServerConfig{Name: "slow", URL: srv.URL}, 20*time.Millisecond)
	_, cerr := client.get(context.Background(), "/api/ports", nil)
	if cerr == nil || cerr.Code != ExitConnect {
		t.Fatalf("err = %+v, want connect timeout", cerr)
	}
}

func TestEnvelopeShape(t *testing.T) {
	success, _ := json.Marshal(Envelope{OK: true, Server: "office", Device: "COM3", Target: "office/COM3", Data: map[string]any{"x": 1}})
	var successMap map[string]json.RawMessage
	if err := json.Unmarshal(success, &successMap); err != nil {
		t.Fatalf("unmarshal success: %v", err)
	}
	for _, key := range []string{"ok", "server", "device", "target", "data"} {
		if _, ok := successMap[key]; !ok {
			t.Fatalf("success envelope missing %q: %s", key, success)
		}
	}

	failure, _ := json.Marshal(Envelope{Error: remoteError("boom", "hint")})
	var failureMap map[string]json.RawMessage
	if err := json.Unmarshal(failure, &failureMap); err != nil {
		t.Fatalf("unmarshal failure: %v", err)
	}
	for _, key := range []string{"ok", "server", "device", "target", "error"} {
		if _, ok := failureMap[key]; !ok {
			t.Fatalf("failure envelope missing %q: %s", key, failure)
		}
	}
	var apiErr struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Hint    string `json:"hint"`
	}
	if err := json.Unmarshal(failureMap["error"], &apiErr); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if apiErr.Code != ExitRemote || apiErr.Message != "boom" || apiErr.Hint != "hint" {
		t.Fatalf("error = %+v", apiErr)
	}
	if _, ok := failureMap["data"]; ok {
		t.Fatal("failure envelope should omit data")
	}
}
