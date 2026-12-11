package tunnel

import (
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/zisen123/serialgateway/internal/config"
)

func TestNewSingleForwardBackwardCompat(t *testing.T) {
	sshCfg := &config.SSHConfig{}

	t.Run("default localhost target", func(t *testing.T) {
		cfg := &config.ReverseTunnelConfig{
			RemotePort: 18080,
			TargetHost: "127.0.0.1",
			LocalPort:  18080,
		}
		rt := New(cfg, sshCfg, slog.Default())

		if len(rt.forwards) != 1 {
			t.Fatalf("len(forwards) = %d, want 1", len(rt.forwards))
		}
		f := rt.forwards[0]
		if f.RemotePort != 18080 || f.TargetHost != "127.0.0.1" || f.TargetPort != 18080 {
			t.Fatalf("forward = %+v, want {RemotePort:18080 TargetHost:127.0.0.1 TargetPort:18080}", f)
		}
	})

	t.Run("custom LAN target", func(t *testing.T) {
		cfg := &config.ReverseTunnelConfig{
			RemotePort: 10022,
			TargetHost: "192.168.1.10",
			LocalPort:  22,
		}
		rt := New(cfg, sshCfg, slog.Default())

		if len(rt.forwards) != 1 {
			t.Fatalf("len(forwards) = %d, want 1", len(rt.forwards))
		}
		f := rt.forwards[0]
		if f.RemotePort != 10022 || f.TargetHost != "192.168.1.10" || f.TargetPort != 22 {
			t.Fatalf("forward = %+v", f)
		}
	})
}

func TestNewMultiForwards(t *testing.T) {
	cfg := &config.ReverseTunnelConfig{Host: "h", Port: 22}
	fs := []ForwardSpec{
		{Label: "COM3", RemotePort: 2203, TargetHost: "127.0.0.1", TargetPort: 2203},
		{Label: "COM25", RemotePort: 2225, TargetHost: "127.0.0.1", TargetPort: 2225},
	}
	rt := NewMulti(cfg, &config.SSHConfig{}, fs, slog.Default())

	if len(rt.forwards) != 2 {
		t.Fatalf("len(forwards) = %d, want 2", len(rt.forwards))
	}
	if rt.forwards[0].RemotePort != 2203 || rt.forwards[1].Label != "COM25" {
		t.Fatalf("forwards = %+v", rt.forwards)
	}
}

func TestRemotePorts(t *testing.T) {
	rt := NewMulti(&config.ReverseTunnelConfig{}, &config.SSHConfig{},
		[]ForwardSpec{{RemotePort: 2203}, {RemotePort: 2225}}, slog.Default())

	got := rt.remotePorts()
	want := []int{2203, 2225}
	if len(got) != len(want) {
		t.Fatalf("remotePorts() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("remotePorts() = %v, want %v", got, want)
		}
	}
}

// fixture 实现真实 SSH 远端转发，并记录每轮连接的监听请求。
// 每个 SSH 连接独占监听集合，不依赖真实 COM 口或外部 SSH 服务。
type reverseSSHFixture struct {
	listener       net.Listener
	config         *gossh.ServerConfig
	mu             sync.Mutex
	clients        map[*gossh.ServerConn]bool
	requests       []int
	cancelEntered  chan struct{}
	cancelBlock    bool
	cancelReject   int // 下列计数及开关在客户端 Start 前配置。
	cancelCalls    int
	fingerprint    string
	sessionHandler func(gossh.NewChannel) // Start 前设置，默认仍拒绝全部 session。
}

func newReverseSSHFixture(t *testing.T) *reverseSSHFixture {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gossh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &gossh.ServerConfig{PasswordCallback: func(gossh.ConnMetadata, []byte) (*gossh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fixture := &reverseSSHFixture{listener: ln, config: cfg, clients: make(map[*gossh.ServerConn]bool), fingerprint: gossh.FingerprintSHA256(signer.PublicKey())}
	t.Cleanup(func() { ln.Close(); fixture.disconnect() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go fixture.serve(conn)
		}
	}()
	return fixture
}

func (f *reverseSSHFixture) disconnect() {
	f.mu.Lock()
	clients := make([]*gossh.ServerConn, 0, len(f.clients))
	for client := range f.clients {
		clients = append(clients, client)
	}
	f.mu.Unlock()
	for _, client := range clients {
		_ = client.Close()
	}
}

func (f *reverseSSHFixture) counts() (int, []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.clients), append([]int(nil), f.requests...)
}

func (f *reverseSSHFixture) serve(raw net.Conn) {
	server, chans, reqs, err := gossh.NewServerConn(raw, f.config)
	if err != nil {
		raw.Close()
		return
	}
	f.mu.Lock()
	f.clients[server] = true
	f.mu.Unlock()
	listeners := make(map[int]net.Listener)
	done := make(chan struct{})
	go func() { _ = server.Wait(); close(done) }()
	defer func() {
		_ = server.Close()
		for _, ln := range listeners {
			_ = ln.Close()
		}
		f.mu.Lock()
		delete(f.clients, server)
		f.mu.Unlock()
	}()
	go func() {
		for ch := range chans {
			if ch.ChannelType() == "session" && f.sessionHandler != nil {
				go f.sessionHandler(ch)
			} else {
				_ = ch.Reject(gossh.Prohibited, "fixture")
			}
		}
	}()
	for req := range reqs {
		var payload struct {
			Host string
			Port uint32
		}
		switch req.Type {
		case "tcpip-forward":
			if gossh.Unmarshal(req.Payload, &payload) != nil {
				_ = req.Reply(false, nil)
				continue
			}
			port := int(payload.Port)
			ln, err := net.Listen("tcp", net.JoinHostPort(payload.Host, strconv.Itoa(port)))
			if err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			listeners[port] = ln
			f.mu.Lock()
			f.requests = append(f.requests, port)
			f.mu.Unlock()
			_ = req.Reply(true, nil)
			go fixtureForwardAccept(server, ln, payload.Host, port)
		case "cancel-tcpip-forward":
			if gossh.Unmarshal(req.Payload, &payload) != nil {
				_ = req.Reply(false, nil)
				continue
			}
			f.mu.Lock()
			f.cancelCalls++
			reject := f.cancelCalls <= f.cancelReject
			f.mu.Unlock()
			if reject {
				_ = req.Reply(false, nil)
				continue
			}
			if ln := listeners[int(payload.Port)]; ln != nil {
				_ = ln.Close()
				delete(listeners, int(payload.Port))
			}
			if f.cancelBlock {
				close(f.cancelEntered)
				<-done // 模拟中转端不答复 CancelForward；Stop 必须关闭 SSH 打断。
				return
			}
			_ = req.Reply(true, nil)
		default:
			_ = req.Reply(false, nil)
		}
	}
}

func fixtureForwardAccept(server *gossh.ServerConn, ln net.Listener, host string, port int) {
	for {
		remote, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer remote.Close()
			originHost, originPort, _ := net.SplitHostPort(remote.RemoteAddr().String())
			number, _ := strconv.Atoi(originPort)
			payload := struct {
				Host       string
				Port       uint32
				OriginHost string
				OriginPort uint32
			}{host, uint32(port), originHost, uint32(number)}
			channel, requests, err := server.OpenChannel("forwarded-tcpip", gossh.Marshal(&payload))
			if err != nil {
				return
			}
			defer channel.Close()
			go gossh.DiscardRequests(requests)
			copied := make(chan struct{}, 1)
			go func() { _, _ = io.Copy(channel, remote); copied <- struct{}{} }()
			_, _ = io.Copy(remote, channel)
			_ = remote.Close()
			_ = channel.Close()
			<-copied
		}()
	}
}

func reverseEchoTarget(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); _, _ = io.Copy(conn, conn) }()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func unusedReversePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func waitReverseCondition(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("等待 SSH fixture 状态超时")
}

func dialReversePort(t *testing.T, port int) net.Conn {
	t.Helper()
	var conn net.Conn
	waitReverseCondition(t, func() bool {
		var err error
		conn, err = net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 100*time.Millisecond)
		return err == nil
	})
	t.Cleanup(func() { conn.Close() })
	return conn
}

func assertReverseEcho(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	message := []byte("shared-forward-still-alive")
	if _, err := conn.Write(message); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, len(message))
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatal(err)
	}
	if string(reply) != string(message) {
		t.Fatalf("回显=%q", reply)
	}
	_ = conn.SetDeadline(time.Time{})
}

func TestReverseRemoveForwardSharedConnectionAndReconnect(t *testing.T) {
	fixture := newReverseSSHFixture(t)
	target := reverseEchoTarget(t)
	port1, port2 := unusedReversePort(t), unusedReversePort(t)
	for port2 == port1 {
		port2 = unusedReversePort(t)
	}
	forwards := []ForwardSpec{{Label: "COM3", RemotePort: port1, TargetHost: "127.0.0.1", TargetPort: target}, {Label: "COM25", RemotePort: port2, TargetHost: "127.0.0.1", TargetPort: target}}
	cfg := &config.ReverseTunnelConfig{Host: "127.0.0.1", Port: fixture.listener.Addr().(*net.TCPAddr).Port, User: "test", Password: "secret", BindAddress: "127.0.0.1", Kind: "serial_ssh"}
	tunnel := NewMulti(cfg, &config.SSHConfig{}, forwards, slog.New(slog.NewTextHandler(io.Discard, nil)))
	tunnel.disableRemoteCleanup = true
	tunnel.Start()
	t.Cleanup(tunnel.Stop)
	first, second := dialReversePort(t, port1), dialReversePort(t, port2)
	assertReverseEcho(t, first)
	assertReverseEcho(t, second)
	if clients, requests := fixture.counts(); clients != 1 || len(requests) != 2 {
		t.Fatalf("fixture connections=%d requests=%v", clients, requests)
	}
	if err := tunnel.RemoveForward(port1); err != nil {
		t.Fatal(err)
	}
	assertReverseEcho(t, second) // 必须是删除前的原连接，而非新建连接。
	if clients, requests := fixture.counts(); clients != 1 || len(requests) != 2 {
		t.Fatal("局部删除重启了共享 SSH")
	}
	_ = first.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := first.Read(make([]byte, 1)); err == nil {
		t.Fatal("被删除转发的活跃连接仍然开放")
	} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatal("被删除转发的活跃连接未关闭")
	}
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port1)), 100*time.Millisecond); err == nil {
		conn.Close()
		t.Fatal("被删除监听仍然开放")
	}
	fixture.disconnect()
	waitReverseCondition(t, func() bool { _, requests := fixture.counts(); return len(requests) >= 3 })
	assertReverseEcho(t, dialReversePort(t, port2))
	_, requests := fixture.counts()
	for _, port := range requests[2:] {
		if port != port2 {
			t.Fatalf("重连恢复了已删除转发: %v", requests)
		}
	}
	if err := tunnel.RemoveForward(port2); err != nil {
		t.Fatal(err)
	}
	waitReverseCondition(t, func() bool { clients, _ := fixture.counts(); return clients == 0 })
	if len(tunnel.remotePorts()) != 0 {
		t.Fatal("最后转发删除后集合不为空")
	}
	if err := tunnel.RemoveForward(port2); err != nil {
		t.Fatal(err)
	}
}

func TestManagerSerialRemovePartialFailureRetriesCancelForward(t *testing.T) {
	good, bad := newReverseSSHFixture(t), newReverseSSHFixture(t)
	bad.cancelReject = 1
	base := unusedReversePort(t)
	for base > 65000 || base < 10 {
		base = unusedReversePort(t)
	}
	m := NewManager(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(m.Stop)
	tunnelConfig := func(name string, fixture *reverseSSHFixture) config.ReverseTunnelConfig {
		return config.ReverseTunnelConfig{Name: name, Kind: "serial_ssh", Host: "127.0.0.1", Port: fixture.listener.Addr().(*net.TCPAddr).Port, User: "test", Password: "secret", BindAddress: "127.0.0.1"}
	}
	// 两个 fixture 共用本机，实际测试转发端口须不同；factory 保留映射标签，
	// 仅将不同中转端的远端监听改到独立端口，Manager ownership 仍用原串口规则。
	badRemote := unusedReversePort(t)
	for badRemote == base+3 || badRemote == base+25 {
		badRemote = unusedReversePort(t)
	}
	factory := m.factory
	m.factory = func(spec tunnelSpec, forwards []ForwardSpec) (Tunnel, error) {
		if spec.cfg.Name == "bad" {
			forwards = append([]ForwardSpec(nil), forwards...)
			for i := range forwards {
				if forwards[i].Label == "COM3" {
					forwards[i].RemotePort = badRemote
				} else {
					forwards[i].RemotePort = unusedReversePort(t)
				}
			}
		}
		child, err := factory(spec, forwards)
		if spec.cfg.Name == "bad" && err == nil {
			return &fixtureRemappedTunnel{ReverseTunnel: child.(*ReverseTunnel), logicalPort: base + 3, actualPort: badRemote}, nil
		}
		return child, err
	}
	cfg := &config.Config{SSH: config.SSHConfig{BasePort: base}, Ports: []config.PortConfig{{Device: "COM3"}, {Device: "COM25"}}, ReverseTunnels: []config.ReverseTunnelConfig{tunnelConfig("good", good), tunnelConfig("bad", bad)}}
	mustPrepareCommit(t, m, cfg)
	waitReverseCondition(t, func() bool { _, a := good.counts(); _, b := bad.counts(); return len(a) == 2 && len(b) == 2 })
	if err := m.RemoveSerialPort("COM3", base+3); err == nil {
		t.Fatal("拒绝取消被接受")
	}
	statuses := m.Snapshot()
	if len(statuses[0].Forwards) != 2 || len(statuses[1].Forwards) != 1 || statuses[0].State != "remove_failed" || statuses[1].State != "remove_failed" {
		t.Fatalf("部分失败登记未匹配实际结果: %+v", statuses)
	}
	if _, err := m.Prepare(cfg); err == nil {
		t.Fatal("失败后 Prepare 错误复活部分已删除规则")
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(badRemote)), time.Second)
	if err != nil {
		t.Fatal("拒绝取消后远端预留意外消失")
	}
	conn.Close()
	if err := m.RemoveSerialPort("COM3", base+3); err != nil {
		t.Fatal(err)
	}
	bad.mu.Lock()
	calls := bad.cancelCalls
	bad.mu.Unlock()
	if calls != 2 {
		t.Fatalf("重试未显式发送取消: %d", calls)
	}
	for _, status := range m.Snapshot() {
		if len(status.Forwards) != 1 || status.State != "accepted" {
			t.Fatalf("重试后集合=%+v", status)
		}
	}
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(badRemote)), time.Second); err == nil {
		conn.Close()
		t.Fatal("重试成功后端口仍占用")
	}
}

type fixtureRemappedTunnel struct {
	*ReverseTunnel
	logicalPort int
	actualPort  int
}

func (t *fixtureRemappedTunnel) RemoveForward(port int) error {
	if port == t.logicalPort {
		port = t.actualPort
	}
	return t.ReverseTunnel.RemoveForward(port)
}

func TestReverseRemoveLastForwardInterruptsSSHHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	cfg := &config.ReverseTunnelConfig{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, User: "test", Password: "secret"}
	tunnel := NewMulti(cfg, &config.SSHConfig{}, []ForwardSpec{{RemotePort: 2203}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	tunnel.Start()
	t.Cleanup(tunnel.Stop)
	select {
	case conn := <-accepted:
		defer conn.Close()
	case <-time.After(time.Second):
		t.Fatal("未进入 SSH 握手")
	}
	removed := make(chan error, 1)
	go func() { removed <- tunnel.RemoveForward(2203) }()
	waitManagerRemove(t, removed)
	if len(tunnel.remotePorts()) != 0 || tunnel.ctx.Err() == nil {
		t.Fatal("删除最后转发没有取消握手")
	}
}

func TestReverseRemoveForwardStopInterruptsCancelForward(t *testing.T) {
	fixture := newReverseSSHFixture(t)
	fixture.cancelEntered, fixture.cancelBlock = make(chan struct{}), true
	target := reverseEchoTarget(t)
	port1, port2 := unusedReversePort(t), unusedReversePort(t)
	for port1 == port2 {
		port2 = unusedReversePort(t)
	}
	cfg := &config.ReverseTunnelConfig{Host: "127.0.0.1", Port: fixture.listener.Addr().(*net.TCPAddr).Port, User: "test", Password: "secret", BindAddress: "127.0.0.1"}
	tunnel := NewMulti(cfg, &config.SSHConfig{}, []ForwardSpec{{RemotePort: port1, TargetHost: "127.0.0.1", TargetPort: target}, {RemotePort: port2, TargetHost: "127.0.0.1", TargetPort: target}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	tunnel.disableRemoteCleanup = true
	tunnel.Start()
	t.Cleanup(tunnel.Stop)
	assertReverseEcho(t, dialReversePort(t, port1))
	assertReverseEcho(t, dialReversePort(t, port2))
	removed := make(chan error, 1)
	go func() { removed <- tunnel.RemoveForward(port1) }()
	waitManagerSignal(t, fixture.cancelEntered, "CancelForward without reply")
	select {
	case err := <-removed:
		if err == nil {
			t.Fatal("不回复取消错误地返回成功")
		}
	case <-time.After(forwardRemoveTimeout + time.Second):
		t.Fatal("不回复取消没有有界返回")
	}
	if len(tunnel.remotePorts()) != 2 {
		t.Fatal("取消超时提前提交了持久删除")
	}
	removed = make(chan error, 1)
	go func() { removed <- tunnel.RemoveForward(port1) }()
	stopped := make(chan struct{})
	go func() { tunnel.Stop(); close(stopped) }()
	waitManagerSignal(t, stopped, "Stop interrupted CancelForward")
	waitManagerRemove(t, removed)
}

func TestNewProxyBridge(t *testing.T) {
	cfg := &config.ReverseTunnelConfig{
		Mode:           "ssh_proxy",
		TargetHost:     "127.0.0.1",
		LocalPort:      22,
		TargetUser:     "root",
		TargetPassword: "secret",
	}
	sshCfg := &config.SSHConfig{}
	bridge := NewProxyBridge(cfg, sshCfg, []byte("pem"), slog.Default())
	if bridge == nil {
		t.Fatal("expected proxy bridge")
	}
	if bridge.cfg != cfg {
		t.Fatal("expected bridge to keep config pointer")
	}
	if bridge.sshCfg != sshCfg {
		t.Fatal("expected bridge to keep ssh config pointer")
	}
}
