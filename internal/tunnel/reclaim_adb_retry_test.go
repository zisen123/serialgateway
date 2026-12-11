package tunnel

import (
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
	gossh "golang.org/x/crypto/ssh"
)

func TestADBReclaimImmediatelyRetriesListener(t *testing.T) {
	fixture := newReverseSSHFixture(t)
	holder, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close() })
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
			_ = request.Reply(true, nil)
			_ = holder.Close()
			_, _ = io.WriteString(channel, `{"state":"reclaimed","reason":"terminated"}`)
			_, _ = channel.SendRequest("exit-status", false, gossh.Marshal(struct{ Code uint32 }{0}))
			return
		}
	}
	cfg := adbReclaimTestConfig(holder.Addr().(*net.TCPAddr).Port)
	addr := fixture.listener.Addr().(*net.TCPAddr)
	cfg.Host, cfg.Port, cfg.RemoteHostKeySHA256 = addr.IP.String(), addr.Port, fixture.fingerprint
	tunnel := New(&cfg, &config.SSHConfig{}, slog.Default())
	tunnel.disableRemoteCleanup = true
	tunnel.Start()
	t.Cleanup(tunnel.Stop)
	deadline := time.Now().Add(2 * time.Second)
	for {
		clients, listeners := fixture.counts()
		if len(listeners) == 1 {
			if clients != 1 || listeners[0] != cfg.RemotePort || executions.Load() != 1 {
				t.Fatalf("unexpected retry: clients=%d listeners=%v exec=%d", clients, listeners, executions.Load())
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("did not retry Listen immediately after reclaim")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 不拨目标 5037，也不使用真实 ADB；只验证回收后同连接的重新绑定。
	tunnel.Stop()
	if executions.Load() != 1 {
		t.Fatal("reclaim executed more than once")
	}
}
