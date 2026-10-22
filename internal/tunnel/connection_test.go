package tunnel

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
	gossh "golang.org/x/crypto/ssh"
)

func TestTunnelStopInterruptsSSHHandshake(t *testing.T) {
	for _, kind := range []string{"reverse", "local_forward"} {
		t.Run(kind, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			accepted := make(chan net.Conn, 1)
			go func() {
				conn, err := listener.Accept()
				if err == nil {
					accepted <- conn
				}
			}()
			cfg := &config.ReverseTunnelConfig{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, User: "test", Password: "secret"}
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			var tun Tunnel
			if kind == "reverse" {
				tun = New(cfg, &config.SSHConfig{}, logger)
			} else {
				tun = NewLocalForward(cfg, logger)
			}
			tun.Start()
			var conn net.Conn
			select {
			case conn = <-accepted:
			case <-time.After(2 * time.Second):
				t.Fatal("no TCP connection")
			}
			defer conn.Close()
			// 服务端保持 TCP 打开但不发送 SSH banner，必须靠取消关闭握手。
			stopped := make(chan struct{})
			go func() { tun.Stop(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(time.Second):
				t.Fatal("Stop waited for SSH handshake timeout")
			}
		})
	}
}

func TestTunnelStopInterruptsRetryAndIsIdempotent(t *testing.T) {
	for _, kind := range []string{"reverse", "local_forward"} {
		t.Run(kind, func(t *testing.T) {
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			cfg := &config.ReverseTunnelConfig{} // 无认证，立即进入 retry 等待。
			var tun Tunnel
			if kind == "reverse" {
				tun = New(cfg, &config.SSHConfig{}, logger)
			} else {
				tun = NewLocalForward(cfg, logger)
			}
			tun.Start()
			tun.Start()
			stopped := make(chan struct{})
			go func() { tun.Stop(); tun.Stop(); tun.Start(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(time.Second):
				t.Fatal("Stop failed to interrupt retry")
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if waitRetry(ctx, 30*time.Second) {
		t.Fatal("cancelled retry waited")
	}
}

func TestDialSSHHandshakeDeadline(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &gossh.ClientConfig{User: "test", HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 50 * time.Millisecond}
	started := time.Now()
	client, err := dialSSH(ctx, listener.Addr().String(), cfg)
	if err == nil {
		client.Close()
		t.Fatal("non-SSH server handshake succeeded")
	}
	if time.Since(started) > time.Second {
		t.Fatal("SSH handshake has no deadline")
	}
	select {
	case conn := <-accepted:
		conn.Close()
	case <-time.After(time.Second):
		t.Fatal("server did not accept")
	}
}

// 最小本地 SSH fixture，仅接收空密码认证；不连接真实中转服务器。
func emptyPasswordSSHServer(t *testing.T) net.Listener {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &gossh.ServerConfig{PasswordCallback: func(_ gossh.ConnMetadata, password []byte) (*gossh.Permissions, error) {
		if len(password) != 0 {
			t.Error("fixture expected empty password")
		}
		return nil, nil
	}}
	cfg.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		server, chans, reqs, err := gossh.NewServerConn(conn, cfg)
		if err != nil {
			conn.Close()
			return
		}
		defer server.Close()
		go gossh.DiscardRequests(reqs)
		for channel := range chans {
			_ = channel.Reject(gossh.Prohibited, "fixture")
		}
	}()
	return listener
}

func TestProxyTargetEmptyPassword(t *testing.T) {
	listener := emptyPasswordSSHServer(t)
	cfg := &config.ReverseTunnelConfig{TargetUser: "root", TargetHost: "127.0.0.1", LocalPort: listener.Addr().(*net.TCPAddr).Port}
	bridge := NewProxyBridge(cfg, &config.SSHConfig{}, nil, slog.Default())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, err := bridge.dialTargetContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if client.RemoteAddr().String() != net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.LocalPort)) {
		t.Fatal("unexpected target")
	}
}

func TestManagerProxyHostKeyPreflight(t *testing.T) {
	t.Chdir(t.TempDir())
	candidate := testTunnel("proxy", 18080)
	candidate.Mode, candidate.TargetUser = "ssh_proxy", "root"
	cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{candidate}}
	m, children := fakeManager()
	if _, err := m.Prepare(cfg); err != nil {
		t.Fatalf("缺失 host_key 应延迟生成: %v", err)
	}
	if _, err := os.Stat("host_key"); !os.IsNotExist(err) {
		t.Fatal("Prepare 创建了 host_key")
	}
	if err := os.WriteFile("host_key", []byte("invalid-private-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Prepare(cfg); err == nil {
		t.Fatal("非法 host_key 被接受")
	}
	if (*children)[0].starts != 0 {
		t.Fatal("校验失败启动了隧道")
	}
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	data, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	encoded := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: data})
	if err := os.WriteFile("host_key", encoded, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Prepare(cfg); err != nil {
		t.Fatalf("合法 host_key 被拒绝: %v", err)
	}
	cfg.ReverseTunnels[0].PrivateKeyFile = filepath.Join(t.TempDir(), "auth_key")
	if err := os.WriteFile(cfg.ReverseTunnels[0].PrivateKeyFile, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Prepare(cfg); err != nil {
		t.Fatalf("合法认证密钥被拒绝: %v", err)
	}
}

func TestManagerAcceptsProxyEmptyPassword(t *testing.T) {
	m, children := fakeManager()
	candidate := testTunnel("proxy", 18080)
	candidate.Mode, candidate.TargetUser = "ssh_proxy", "root"
	cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{candidate}}
	plan, err := m.Prepare(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(*children) != 1 || (*children)[0].starts != 0 {
		t.Fatal("Prepare did not preserve staged proxy")
	}
	if got := m.Commit(plan); len(got) != 1 {
		t.Fatal("empty-password proxy not accepted")
	}
}
