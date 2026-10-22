package http

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gliderssh "github.com/gliderlabs/ssh"
	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/core"
	"github.com/zisen123/serialgateway/internal/tunnel"
	gossh "golang.org/x/crypto/ssh"
)

const reloadE2EPassword = "local-reload-test-only"

// relay 只允许回环转发，不提供 shell；测试中的任何远端 cleanup 都会被记录为失败。
// 逻辑远端端口映射到独立的 :0 监听，避免 serial_ssh 同号端口与本机串口 SSH 监听冲突。
// forwarded-tcpip 仍携带请求的逻辑端口，真实经过 SSH 通道和 TCP socket 传输。
type reloadE2ERelay struct {
	server   *gliderssh.Server
	listener net.Listener
	mu       sync.Mutex
	forwards map[uint32]net.Listener
	active   map[net.Conn]struct{}
	closed   bool
	workers  sync.WaitGroup
	sessions atomic.Int32
}

func newReloadE2ERelay(t *testing.T) *reloadE2ERelay {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &reloadE2ERelay{listener: ln, forwards: make(map[uint32]net.Listener), active: make(map[net.Conn]struct{})}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		ln.Close()
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(key)
	if err != nil {
		ln.Close()
		t.Fatal(err)
	}
	r.server = &gliderssh.Server{
		HostSigners: []gliderssh.Signer{signer},
		PasswordHandler: func(ctx gliderssh.Context, password string) bool {
			return ctx.User() == "reload-test" && password == reloadE2EPassword
		},
		LocalPortForwardingCallback: func(_ gliderssh.Context, host string, _ uint32) bool {
			return host == "127.0.0.1"
		},
		ChannelHandlers: map[string]gliderssh.ChannelHandler{
			"direct-tcpip": gliderssh.DirectTCPIPHandler,
			"session": func(_ *gliderssh.Server, _ *gossh.ServerConn, ch gossh.NewChannel, _ gliderssh.Context) {
				r.sessions.Add(1)
				_ = ch.Reject(gossh.Prohibited, "测试 relay 禁止 shell 和远端 cleanup")
			},
		},
		RequestHandlers: map[string]gliderssh.RequestHandler{
			"tcpip-forward":        r.forwardRequest,
			"cancel-tcpip-forward": r.forwardRequest,
			"keepalive@openssh.com": func(_ gliderssh.Context, _ *gliderssh.Server, _ *gossh.Request) (bool, []byte) {
				return true, nil
			},
		},
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- r.server.Serve(ln) }()
	t.Cleanup(func() {
		r.mu.Lock()
		r.closed = true
		for _, forward := range r.forwards {
			_ = forward.Close()
		}
		for conn := range r.active {
			_ = conn.Close()
		}
		r.mu.Unlock()
		_ = r.server.Close()
		_ = ln.Close()
		select {
		case err := <-serveDone:
			if !errors.Is(err, gliderssh.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				t.Errorf("relay 退出: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("relay Serve 未及时退出")
		}
		workersDone := make(chan struct{})
		go func() { r.workers.Wait(); close(workersDone) }()
		select {
		case <-workersDone:
		case <-time.After(3 * time.Second):
			t.Error("relay 转发工作协程未及时退出")
		}
		if n := r.sessions.Load(); n != 0 {
			t.Errorf("隧道尝试打开 %d 个 relay session，热加载不得执行远端 cleanup", n)
		}
	})
	return r
}

func (r *reloadE2ERelay) forwardRequest(ctx gliderssh.Context, _ *gliderssh.Server, req *gossh.Request) (bool, []byte) {
	var payload struct {
		BindAddress string
		BindPort    uint32
	}
	if err := gossh.Unmarshal(req.Payload, &payload); err != nil || payload.BindAddress != "127.0.0.1" || payload.BindPort == 0 {
		return false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if req.Type == "cancel-tcpip-forward" {
		if ln := r.forwards[payload.BindPort]; ln != nil {
			_ = ln.Close()
			delete(r.forwards, payload.BindPort)
		}
		return true, nil
	}
	if r.closed || r.forwards[payload.BindPort] != nil {
		return false, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return false, nil
	}
	r.forwards[payload.BindPort] = ln
	conn := ctx.Value(gliderssh.ContextKeyConn).(*gossh.ServerConn)
	closeOnDisconnect := context.AfterFunc(ctx, func() { _ = ln.Close() })
	r.workers.Add(1)
	go func() {
		defer r.workers.Done()
		defer closeOnDisconnect()
		defer ln.Close()
		defer func() {
			r.mu.Lock()
			if r.forwards[payload.BindPort] == ln {
				delete(r.forwards, payload.BindPort)
			}
			r.mu.Unlock()
		}()
		for {
			remote, err := ln.Accept()
			if err != nil {
				return
			}
			r.mu.Lock()
			if r.closed {
				r.mu.Unlock()
				remote.Close()
				return
			}
			r.active[remote] = struct{}{}
			r.workers.Add(1)
			r.mu.Unlock()
			go r.bridge(conn, remote, payload.BindPort)
		}
	}()
	return true, gossh.Marshal(struct{ Port uint32 }{payload.BindPort})
}

func (r *reloadE2ERelay) bridge(conn *gossh.ServerConn, remote net.Conn, port uint32) {
	defer r.workers.Done()
	defer remote.Close()
	defer func() {
		r.mu.Lock()
		delete(r.active, remote)
		r.mu.Unlock()
	}()
	origin := remote.RemoteAddr().(*net.TCPAddr)
	payload := gossh.Marshal(struct {
		ConnectedAddress string
		ConnectedPort    uint32
		OriginAddress    string
		OriginPort       uint32
	}{"127.0.0.1", port, origin.IP.String(), uint32(origin.Port)})
	channel, requests, err := conn.OpenChannel("forwarded-tcpip", payload)
	if err != nil {
		return
	}
	defer channel.Close()
	go gossh.DiscardRequests(requests)
	copyDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(channel, remote)
		_ = channel.Close()
		close(copyDone)
	}()
	_, _ = io.Copy(remote, channel)
	_ = remote.Close()
	<-copyDone
}

func (r *reloadE2ERelay) config(name, kind string) config.ReverseTunnelConfig {
	return config.ReverseTunnelConfig{
		Name: name, Kind: kind, Host: "127.0.0.1", Port: r.listener.Addr().(*net.TCPAddr).Port,
		User: "reload-test", Password: reloadE2EPassword, BindAddress: "127.0.0.1", TargetHost: "127.0.0.1",
	}
}

func (r *reloadE2ERelay) address(port int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ln := r.forwards[uint32(port)]; ln != nil {
		return ln.Addr().String()
	}
	return ""
}

func newReloadE2EEcho(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	active := make(map[net.Conn]struct{})
	closed := false
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if closed {
				mu.Unlock()
				conn.Close()
				return
			}
			active[conn] = struct{}{}
			workers.Add(1)
			mu.Unlock()
			go func() {
				defer workers.Done()
				defer conn.Close()
				defer func() { mu.Lock(); delete(active, conn); mu.Unlock() }()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	t.Cleanup(func() {
		mu.Lock()
		closed = true
		_ = ln.Close()
		for conn := range active {
			_ = conn.Close()
		}
		mu.Unlock()
		done := make(chan struct{})
		go func() { workers.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("echo target 未及时退出")
		}
	})
	return ln.Addr().(*net.TCPAddr).Port
}

func newReloadE2EHTTP(t *testing.T) (*httptest.Server, *config.Config) {
	t.Helper()
	// t.Chdir 修改进程级 cwd，因此这些测试不能使用 t.Parallel。
	workdir := t.TempDir()
	t.Chdir(workdir)
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	cfg.Gateway.HTTPPort = server.Listener.Addr().(*net.TCPAddr).Port
	cfg.SSH.Auth.Password = reloadE2EPassword
	cfg.FileRecording.OutputDir = filepath.Join(workdir, "logs")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pm := core.NewPortManager(cfg, logger)
	runtime := core.NewRuntime(cfg, pm, tunnel.NewManager(logger))
	t.Cleanup(runtime.Shutdown)
	server.Config.Handler = NewGatewayWithRuntime(runtime, pm, "", logger).Handler()
	server.Start()
	t.Cleanup(server.Close)
	return server, cfg
}

func postReloadE2E(t *testing.T, server *httptest.Server, additions core.Additions) core.ReloadResult {
	t.Helper()
	body, err := json.Marshal(additions)
	if err != nil {
		t.Fatal(err)
	}
	client := server.Client()
	client.Timeout = 3 * time.Second
	response, err := client.Post(server.URL+"/api/reload", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST reload: %v", err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusAccepted {
		t.Fatalf("POST reload: %d %s", response.StatusCode, data)
	}
	var result core.ReloadResult
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if result.State != "accepted" {
		t.Fatalf("reload 状态: %+v", result)
	}
	return result
}

func reloadE2ERoundTrip(conn net.Conn, payload string, deadline time.Time) error {
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	if _, err := io.Copy(conn, bytes.NewBufferString(payload)); err != nil {
		return err
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		return err
	}
	if string(got) != payload {
		return fmt.Errorf("echo = %q，期望 %q", got, payload)
	}
	return conn.SetDeadline(time.Time{})
}

func waitReloadE2EEcho(t *testing.T, address func() string, payload string) net.Conn {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		if addr := address(); addr != "" {
			conn, err := net.DialTimeout("tcp", addr, min(200*time.Millisecond, time.Until(deadline)))
			if err == nil {
				err = reloadE2ERoundTrip(conn, payload, time.Now().Add(min(300*time.Millisecond, time.Until(deadline))))
				if err == nil {
					t.Cleanup(func() { _ = conn.Close() })
					return conn
				}
				conn.Close()
			}
			lastErr = err
		}
		<-time.After(min(20*time.Millisecond, max(time.Duration(0), time.Until(deadline))))
	}
	t.Fatalf("5 秒内未完成真实 echo 往返: %v", lastErr)
	return nil
}

func assertReloadE2EEcho(t *testing.T, conn net.Conn, payload string) {
	t.Helper()
	if err := reloadE2ERoundTrip(conn, payload, time.Now().Add(2*time.Second)); err != nil {
		t.Fatalf("原有 TCP 连接无法继续往返: %v", err)
	}
}

func TestReloadE2EReverseTCPPreservesExistingConnection(t *testing.T) {
	relay := newReloadE2ERelay(t)
	firstTarget := newReloadE2EEcho(t)
	secondTarget := newReloadE2EEcho(t)
	server, _ := newReloadE2EHTTP(t)
	first := relay.config("first-echo", "tcp")
	first.RemotePort, first.LocalPort = 31001, firstTarget
	addition := core.Additions{ReverseTunnels: []config.ReverseTunnelConfig{first}}
	result := postReloadE2E(t, server, addition)
	if len(result.TunnelsAdded) != 1 || result.TunnelsAdded[0] != "first-echo" {
		t.Fatalf("首条隧道未被登记: %+v", result)
	}
	original := waitReloadE2EEcho(t, func() string { return relay.address(31001) }, "first-before-reload\x00\xff\n")

	result = postReloadE2E(t, server, addition)
	if len(result.TunnelsAdded) != 0 || len(result.PortsAdded) != 0 {
		t.Fatalf("重复 reload 不是幂等请求: %+v", result)
	}
	assertReloadE2EEcho(t, original, "first-after-identical-reload\n")

	second := relay.config("second-echo", "tcp")
	second.RemotePort, second.LocalPort = 31002, secondTarget
	result = postReloadE2E(t, server, core.Additions{ReverseTunnels: []config.ReverseTunnelConfig{second}})
	if len(result.TunnelsAdded) != 1 || result.TunnelsAdded[0] != "second-echo" {
		t.Fatalf("追加第二条隧道失败: %+v", result)
	}
	secondConn := waitReloadE2EEcho(t, func() string { return relay.address(31002) }, "second-new-tunnel\r\n")
	assertReloadE2EEcho(t, original, "first-after-second-tunnel\n")
	assertReloadE2EEcho(t, secondConn, "second-remains-usable\n")
}

func TestReloadE2ELocalForwardPreservesExistingConnection(t *testing.T) {
	relay := newReloadE2ERelay(t)
	firstTarget := newReloadE2EEcho(t)
	secondTarget := newReloadE2EEcho(t)
	server, cfg := newReloadE2EHTTP(t)
	_, firstLocal := availableCOM(t, cfg.SSH.BasePort)
	first := relay.config("first-local-echo", "local_forward")
	first.LocalPort, first.RemotePort = firstLocal, firstTarget
	addition := core.Additions{ReverseTunnels: []config.ReverseTunnelConfig{first}}
	result := postReloadE2E(t, server, addition)
	if len(result.TunnelsAdded) != 1 || result.TunnelsAdded[0] != "first-local-echo" {
		t.Fatalf("local_forward 未被登记: %+v", result)
	}
	original := waitReloadE2EEcho(t, func() string { return fmt.Sprintf("127.0.0.1:%d", firstLocal) }, "local-before-reload\x00\xff\n")

	result = postReloadE2E(t, server, addition)
	if len(result.TunnelsAdded) != 0 || len(result.PortsAdded) != 0 {
		t.Fatalf("local_forward 重复 reload 不是幂等请求: %+v", result)
	}
	assertReloadE2EEcho(t, original, "local-after-identical-reload\n")

	_, secondLocal := availableCOM(t, cfg.SSH.BasePort)
	second := relay.config("second-local-echo", "local_forward")
	second.LocalPort, second.RemotePort = secondLocal, secondTarget
	result = postReloadE2E(t, server, core.Additions{ReverseTunnels: []config.ReverseTunnelConfig{second}})
	if len(result.TunnelsAdded) != 1 || result.TunnelsAdded[0] != "second-local-echo" {
		t.Fatalf("追加 local_forward 失败: %+v", result)
	}
	secondConn := waitReloadE2EEcho(t, func() string { return fmt.Sprintf("127.0.0.1:%d", secondLocal) }, "second-local-new-tunnel\r\n")
	assertReloadE2EEcho(t, original, "local-first-after-second-tunnel\n")
	assertReloadE2EEcho(t, secondConn, "local-second-remains-usable\n")
}

func waitReloadE2ESerialSSH(t *testing.T, relay *reloadE2ERelay, port int) *gossh.Client {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		if addr := relay.address(port); addr != "" {
			conn, err := net.DialTimeout("tcp", addr, min(200*time.Millisecond, time.Until(deadline)))
			if err == nil {
				_ = conn.SetDeadline(time.Now().Add(min(time.Second, time.Until(deadline))))
				sshConn, channels, requests, handshakeErr := gossh.NewClientConn(conn, addr, &gossh.ClientConfig{
					User: "serial-test", Auth: []gossh.AuthMethod{gossh.Password(reloadE2EPassword)},
					HostKeyCallback: gossh.InsecureIgnoreHostKey(),
				})
				if handshakeErr == nil {
					_ = conn.SetDeadline(time.Time{})
					client := gossh.NewClient(sshConn, channels, requests)
					t.Cleanup(func() { _ = client.Close() })
					return client
				}
				conn.Close()
				err = handshakeErr
			}
			lastErr = err
		}
		<-time.After(min(20*time.Millisecond, max(time.Duration(0), time.Until(deadline))))
	}
	t.Fatalf("5 秒内未通过 relay 完成串口 SSH 握手: %v", lastErr)
	return nil
}

func assertReloadE2ESerialSSHAlive(t *testing.T, client *gossh.Client) {
	t.Helper()
	// 只发送全局 SSH 请求，不打开 session channel，避免触发 handleSession 的真实 COM Open。
	done := make(chan error, 1)
	go func() {
		_, _, err := client.SendRequest("reload-e2e-probe", true, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("原有串口 SSH 连接已断开: %v", err)
		}
	case <-time.After(2 * time.Second):
		_ = client.Close()
		t.Fatal("串口 SSH 全局请求未在 deadline 内返回")
	}
}

func TestReloadE2ESerialSSHAddsPortWithoutOpeningCOM(t *testing.T) {
	relay := newReloadE2ERelay(t)
	server, cfg := newReloadE2EHTTP(t)
	firstDevice, firstPort := availableCOM(t, cfg.SSH.BasePort)
	serialTunnel := relay.config("", "serial_ssh")
	addition := core.Additions{
		Ports: []config.PortConfig{{Device: firstDevice, Baudrate: 9600}}, SerialSSHTunnel: &serialTunnel,
	}
	result := postReloadE2E(t, server, addition)
	if len(result.PortsAdded) != 1 || result.PortsAdded[0] != firstDevice || len(result.TunnelsAdded) != 1 || result.TunnelsAdded[0] != "serial_ssh_tunnel" {
		t.Fatalf("串口及 serial_ssh 未同步登记: %+v", result)
	}
	original := waitReloadE2ESerialSSH(t, relay, firstPort)
	assertReloadE2ESerialSSHAlive(t, original)

	result = postReloadE2E(t, server, addition)
	if len(result.PortsAdded) != 0 || len(result.TunnelsAdded) != 0 {
		t.Fatalf("串口及 serial_ssh 重复 reload 不是幂等请求: %+v", result)
	}
	assertReloadE2ESerialSSHAlive(t, original)

	secondDevice, secondPort := availableCOM(t, cfg.SSH.BasePort)
	// 只追加串口，不重复提供隧道，验证既存 serial_ssh 自动补齐新转发且不重启旧连接。
	result = postReloadE2E(t, server, core.Additions{Ports: []config.PortConfig{{Device: secondDevice, Baudrate: 57600}}})
	if len(result.PortsAdded) != 1 || result.PortsAdded[0] != secondDevice {
		t.Fatalf("追加串口失败: %+v", result)
	}
	second := waitReloadE2ESerialSSH(t, relay, secondPort)
	assertReloadE2ESerialSSHAlive(t, second)
	assertReloadE2ESerialSSHAlive(t, original)

	response, err := server.Client().Get(server.URL + "/api/mappings")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var mappings struct {
		Mappings []struct {
			Device    string `json:"serial_port"`
			Port      int    `json:"ssh_port"`
			Baudrate  int    `json:"baudrate"`
			Connected bool   `json:"connected"`
		} `json:"mappings"`
	}
	if err := json.NewDecoder(response.Body).Decode(&mappings); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || len(mappings.Mappings) != 2 {
		t.Fatalf("查询串口映射失败: HTTP %d %+v", response.StatusCode, mappings)
	}
	seen := make(map[string]bool)
	for _, mapping := range mappings.Mappings {
		seen[mapping.Device] = true
		wantPort, wantBaudrate := firstPort, 9600
		if mapping.Device == secondDevice {
			wantPort, wantBaudrate = secondPort, 57600
		}
		if mapping.Connected || mapping.Port != wantPort || mapping.Baudrate != wantBaudrate {
			t.Errorf("串口不得被打开，且应保留对应端口与波特率: %+v", mapping)
		}
	}
	if !seen[firstDevice] || !seen[secondDevice] {
		t.Fatalf("映射不包含全部新增串口: %+v", mappings)
	}
}
