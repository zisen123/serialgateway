package tunnel

import (
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
	gossh "golang.org/x/crypto/ssh"
)

func adbReclaimTestConfig(port int) config.ReverseTunnelConfig {
	cfg := testTunnel("adb", port)
	cfg.Kind, cfg.Mode = "tcp", "tcp"
	cfg.LocalPort, cfg.TargetHost, cfg.BindAddress = 5037, "127.0.0.1", "127.0.0.1"
	cfg.RemotePortPolicy = "reclaim_adb"
	cfg.RemoteHostKeySHA256 = "SHA256:" + base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	return cfg
}

func TestManagerADBReclaimPolicyValidation(t *testing.T) {
	cases := map[string]func(*config.ReverseTunnelConfig){
		"unknown policy":  func(c *config.ReverseTunnelConfig) { c.RemotePortPolicy = "kill" },
		"serial":          func(c *config.ReverseTunnelConfig) { c.Kind = "serial_ssh" },
		"local":           func(c *config.ReverseTunnelConfig) { c.Kind = "local_forward" },
		"proxy":           func(c *config.ReverseTunnelConfig) { c.Mode = "ssh_proxy"; c.TargetUser = "root" },
		"public bind":     func(c *config.ReverseTunnelConfig) { c.BindAddress = "0.0.0.0" },
		"hostname bind":   func(c *config.ReverseTunnelConfig) { c.BindAddress = "localhost" },
		"nonlocal target": func(c *config.ReverseTunnelConfig) { c.TargetHost = "192.168.1.10" },
		"nonadb target":   func(c *config.ReverseTunnelConfig) { c.LocalPort = 22 },
		"native adb port": func(c *config.ReverseTunnelConfig) { c.RemotePort = 5037 },
		"root":            func(c *config.ReverseTunnelConfig) { c.User = "root" },
		"missing pin":     func(c *config.ReverseTunnelConfig) { c.RemoteHostKeySHA256 = "" },
		"invalid pin":     func(c *config.ReverseTunnelConfig) { c.RemoteHostKeySHA256 = "SHA256:notvalid" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m, children := fakeManager()
			candidate := adbReclaimTestConfig(18090)
			mutate(&candidate)
			if _, err := m.Prepare(&config.Config{ReverseTunnels: []config.ReverseTunnelConfig{candidate}}); err == nil {
				t.Fatal("unsafe reclaim policy accepted")
			}
			if len(*children) != 0 {
				t.Fatal("invalid policy constructed children")
			}
		})
	}
	m, _ := fakeManager()
	cfg := &config.Config{AdbReverseTunnel: adbReclaimTestConfig(18090)}
	mustPrepareCommit(t, m, cfg)
	if m.Snapshot()[0].RemotePortPolicy != "reclaim_adb" {
		t.Fatal("snapshot lost policy")
	}
	cfg.AdbReverseTunnel.RemotePortPolicy = "retry"
	if _, err := m.Prepare(cfg); err == nil {
		t.Fatal("existing policy changed")
	}
}

func TestManagerRetryPolicyIsDefaultAndIdempotent(t *testing.T) {
	m, children := fakeManager()
	cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("safe", 18090)}}
	mustPrepareCommit(t, m, cfg)
	cfg.ReverseTunnels[0].RemotePortPolicy = "retry"
	if names := mustPrepareCommit(t, m, cfg); len(names) != 0 || len(*children) != 1 {
		t.Fatal("empty and retry policies are not equivalent")
	}
	if m.Snapshot()[0].RemotePortPolicy != "retry" {
		t.Fatal("default policy missing")
	}
}

func reclaimFixtureClient(t *testing.T, fixture *reverseSSHFixture) *gossh.Client {
	t.Helper()
	cfg, err := clientConfig("test", "test", "")
	if err != nil {
		t.Fatal(err)
	}
	pinRemoteHostKey(cfg, fixture.fingerprint)
	client, err := dialSSH(context.Background(), fixture.listener.Addr().String(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestRemoteHostKeyPin(t *testing.T) {
	fixture := newReverseSSHFixture(t)
	cfg, _ := clientConfig("test", "test", "")
	pinRemoteHostKey(cfg, adbReclaimTestConfig(18090).RemoteHostKeySHA256)
	if client, err := dialSSH(context.Background(), fixture.listener.Addr().String(), cfg); err == nil {
		client.Close()
		t.Fatal("untrusted host key accepted")
	}
	reclaimFixtureClient(t, fixture)
}

func TestReclaimRemoteADBCancelUnansweredSession(t *testing.T) {
	fixture := newReverseSSHFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	fixture.sessionHandler = func(ch gossh.NewChannel) {
		close(entered)
		<-release
		_ = ch.Reject(gossh.Prohibited, "cancelled")
	}
	client := reclaimFixtureClient(t, fixture)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- reclaimRemoteADB(ctx, client, 18090) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("no session request")
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("error=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel blocked on NewSession")
	}
}

func TestReclaimRemoteADBCancelUnansweredExec(t *testing.T) {
	fixture := newReverseSSHFixture(t)
	entered := make(chan struct{})
	fixture.sessionHandler = func(ch gossh.NewChannel) {
		channel, requests, err := ch.Accept()
		if err != nil {
			return
		}
		defer channel.Close()
		for request := range requests {
			if request.Type == "exec" {
				close(entered)
			}
		}
	}
	client := reclaimFixtureClient(t, fixture)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- reclaimRemoteADB(ctx, client, 18090) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("no exec request")
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("error=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel blocked on exec")
	}
}

func TestADBReclaimRetryAndCooldown(t *testing.T) {
	for _, policy := range []string{"retry", "reclaim_adb"} {
		t.Run(policy, func(t *testing.T) {
			fixture := newReverseSSHFixture(t)
			holder, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { holder.Close() })
			port := holder.Addr().(*net.TCPAddr).Port
			var executions atomic.Int32
			fixture.sessionHandler = func(ch gossh.NewChannel) {
				channel, requests, err := ch.Accept()
				if err != nil {
					return
				}
				defer channel.Close()
				for request := range requests {
					if request.Type != "exec" {
						_ = request.Reply(false, nil)
						continue
					}
					executions.Add(1)
					var command struct{ Command string }
					if gossh.Unmarshal(request.Payload, &command) != nil || !strings.HasPrefix(command.Command, "python3 -I -c '") {
						_ = request.Reply(false, nil)
						return
					}
					_ = request.Reply(true, nil)
					_, _ = io.WriteString(channel, `{"state":"refused","reason":"not_adb"}`)
					_, _ = channel.SendRequest("exit-status", false, gossh.Marshal(struct{ Code uint32 }{3}))
					return
				}
			}
			cfg := adbReclaimTestConfig(port)
			addr := fixture.listener.Addr().(*net.TCPAddr)
			cfg.Host, cfg.Port = addr.IP.String(), addr.Port
			cfg.RemoteHostKeySHA256, cfg.RemotePortPolicy = fixture.fingerprint, policy
			tunnel := New(&cfg, &config.SSHConfig{}, slog.Default())
			tunnel.disableRemoteCleanup = true
			for i := 0; i < 2; i++ {
				if err := tunnel.connect(); err == nil {
					t.Fatal("occupied port unexpectedly bound")
				}
			}
			want := int32(0)
			if policy == "reclaim_adb" {
				want = 1
			}
			if got := executions.Load(); got != want {
				t.Fatalf("exec count=%d want=%d", got, want)
			}
		})
	}
}

func TestReclaimOutputBounded(t *testing.T) {
	var output reclaimOutput
	data := []byte(strings.Repeat("x", 2048))
	if n, err := output.Write(data); n != len(data) || err != nil {
		t.Fatal("writer interrupted SSH copy")
	}
	if !output.exceeded || output.Len() != 1024 {
		t.Fatal("remote output is unbounded")
	}
}
