package ssh

import (
	"bufio"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
)

func TestSSHPortMapping(t *testing.T) {
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	mapping := PortMapping("COM3", cfg)
	if mapping != 2203 {
		t.Errorf("expected COM3->2203, got %d", mapping)
	}
	mapping8 := PortMapping("COM8", cfg)
	if mapping8 != 2208 {
		t.Errorf("expected COM8->2208, got %d", mapping8)
	}
}

func TestNewSSHServer(t *testing.T) {
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	srv, err := NewSSHServer("COM3", cfg, slog.Default())
	if err != nil {
		t.Fatalf("NewSSHServer failed: %v", err)
	}
	if srv.Port() != 2203 {
		t.Errorf("expected port 2203, got %d", srv.Port())
	}
}

func TestNewSSHServerValidatesPortRange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		device string
		base   int
		valid  bool
	}{
		{name: "zero", device: "COM1", base: -1},
		{name: "negative", device: "COM1", base: -2},
		{name: "overflow", device: "COM1", base: 65535},
		{name: "invalid device", device: "invalid", base: 2200},
		{name: "minimum", device: "COM1", base: 0, valid: true},
		{name: "maximum", device: "COM1", base: 65534, valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{}
			config.ApplyDefaults(cfg)
			cfg.SSH.BasePort = tc.base
			srv, err := NewSSHServer(tc.device, cfg, slog.Default())
			if (err == nil) != tc.valid {
				t.Fatalf("NewSSHServer: server=%v error=%v, valid=%v", srv, err, tc.valid)
			}
		})
	}
}

func sshTestConfig(t *testing.T) (*config.Config, *slog.Logger) {
	t.Helper()
	t.Chdir(t.TempDir())
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := LoadOrGenerateHostKeyPEM("host_key", logger); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.SSH.BasePort = listener.Addr().(*net.TCPAddr).Port - 1
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return cfg, logger
}

func newTestSSHServer(t *testing.T, cfg *config.Config, logger *slog.Logger) *SSHServer {
	t.Helper()
	srv, err := NewSSHServer("COM1", cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Stop(); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	return srv
}

func TestSSHServerStartListenFailureAndRetry(t *testing.T) {
	cfg, logger := sshTestConfig(t)
	occupied, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = occupied.Close() })
	cfg.SSH.BasePort = occupied.Addr().(*net.TCPAddr).Port - 1
	srv := newTestSSHServer(t, cfg, logger)
	if err := srv.Start(); err == nil {
		t.Fatal("Start should report the occupied port synchronously")
	}
	if srv.IsRunning() {
		t.Fatal("failed Start must not leave the server running")
	}
	if err := occupied.Close(); err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("retry Start: %v", err)
	}
	if !srv.IsRunning() {
		t.Fatal("successful Start must set running")
	}
	if srv.Session().IsConnected() {
		t.Fatal("Start must not open a real serial port")
	}
}

func TestSSHServerRejectsInvalidHostKey(t *testing.T) {
	cfg, logger := sshTestConfig(t)
	if err := os.WriteFile("host_key", []byte("invalid key"), 0600); err != nil {
		t.Fatal(err)
	}
	srv := newTestSSHServer(t, cfg, logger)
	if err := srv.Start(); err == nil {
		t.Fatal("Start should reject an invalid host key")
	}
	if srv.IsRunning() {
		t.Fatal("invalid host key must not set running")
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(srv.Port())))
	if err != nil {
		t.Fatalf("invalid host key must not retain the listening port: %v", err)
	}
	_ = listener.Close()
}

func TestSSHServerImmediateStopAndRestart(t *testing.T) {
	cfg, logger := sshTestConfig(t)
	srv := newTestSSHServer(t, cfg, logger)
	for i := 0; i < 30; i++ {
		if err := srv.Start(); err != nil {
			t.Fatalf("Start %d: %v", i, err)
		}
		if err := srv.Start(); err != nil {
			t.Fatalf("repeated Start %d: %v", i, err)
		}
		if err := srv.Stop(); err != nil {
			t.Fatalf("Stop %d: %v", i, err)
		}
		if srv.IsRunning() {
			t.Fatal("Stop must clear running")
		}
		listener, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(srv.Port())))
		if err != nil {
			t.Fatalf("Stop %d must release the listening port: %v", i, err)
		}
		_ = listener.Close()
	}
	if err := srv.Stop(); err != nil {
		t.Fatalf("repeated Stop: %v", err)
	}
}

func TestSSHServerServeFailureClearsRunning(t *testing.T) {
	cfg, logger := sshTestConfig(t)
	srv := newTestSSHServer(t, cfg, logger)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	listener := srv.listener
	srv.mu.Unlock()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for srv.IsRunning() {
		if time.Now().After(deadline) {
			t.Fatal("Serve failure must clear running")
		}
		time.Sleep(time.Millisecond)
	}
	if err := srv.Stop(); err != nil {
		t.Fatalf("Stop after Serve failure: %v", err)
	}
}

func TestSSHServerStopClosesUnauthenticatedConnection(t *testing.T) {
	cfg, logger := sshTestConfig(t)
	srv := newTestSSHServer(t, cfg, logger)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(srv.Port())), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	banner, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(banner, "SSH-2.0-") {
		t.Fatalf("server banner=%q error=%v", banner, err)
	}
	// 不发送客户端版本，确保连接仍停留在 SSH 库尚未登记的握手阶段。
	if err := srv.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ReadByte(); err == nil {
		t.Fatal("stopped server must close an unauthenticated connection")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatalf("unauthenticated connection remained open after Stop: %v", err)
	}
	if srv.Session().IsConnected() {
		t.Fatal("the incomplete handshake must not open a real serial port")
	}
}

func TestSSHServerConcurrentStartStop(t *testing.T) {
	cfg, logger := sshTestConfig(t)
	srv := newTestSSHServer(t, cfg, logger)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 15; j++ {
				if err := srv.Start(); err != nil {
					t.Errorf("Start: %v", err)
				}
				_ = srv.IsRunning()
				if err := srv.Stop(); err != nil {
					t.Errorf("Stop: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	if srv.IsRunning() {
		t.Fatal("all workers stopped the server")
	}
}
