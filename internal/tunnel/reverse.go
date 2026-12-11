package tunnel

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/zisen123/serialgateway/internal/config"
	gatewayssh "github.com/zisen123/serialgateway/internal/ssh"
)

// ForwardSpec describes one remote listener -> local target forwarding rule.
type ForwardSpec struct {
	Label      string `json:"label,omitempty"` // 日志标签，例如 COM3
	RemotePort int    `json:"remote_port"`     // 远端监听端口
	TargetHost string `json:"target_host"`     // 目标主机
	TargetPort int    `json:"target_port"`     // 目标端口
}

type ReverseTunnel struct {
	cfg      *config.ReverseTunnelConfig
	sshCfg   *config.SSHConfig
	forwards []ForwardSpec
	logger   *slog.Logger
	*tunnelLifecycle
	disableRemoteCleanup bool
	lastADBReclaim       time.Time  // 仅由 connect 主协程访问，跨重连保留冷却。
	forwardMu            sync.Mutex // 保护重连集合和当前 attempt 的发布。
	removeMu             sync.Mutex // 串行撤销，重复调用等待同一次清理完成。
	attempt              *reverseAttempt
	removing             map[int]bool // 撤销确认前保留持久规则，但重连暂不建立它。
}

const forwardRemoveTimeout = 2 * time.Second

// 每轮 SSH 连接独立拥有监听集合；仅 connect 主协程修改该集合。
type reverseAttempt struct {
	ctx      context.Context
	commands chan removeForwardCommand
	done     chan struct{}
}

type removeForwardCommand struct {
	port   int
	result chan *forwardCloseResult
}

type activeForward struct {
	ln        net.Listener
	spec      ForwardSpec
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup // accept 和该监听的连接均计入，撤销后等待清理。
	closeOnce sync.Once
	result    *forwardCloseResult // 指针仅由 connect 主协程更新。
}

type forwardCloseResult struct {
	done chan struct{}
	err  error // done 关闭后可安全读取，重试使用新的结果对象。
}

// Close 会等待 cancel-tcpip-forward 回复，不能占用主循环或任何登记锁。
func (f *activeForward) close() <-chan struct{} {
	f.closeOnce.Do(func() {
		f.cancel()
		result := f.result
		go func() {
			result.err = f.ln.Close()
			f.wg.Wait()
			close(result.done)
		}()
	})
	return f.result.done
}

// New builds a single-forward tunnel from cfg, preserving the legacy behavior of
// reverse_tunnel / adb_reverse_tunnel (one remote_port -> target_host:local_port).
func New(cfg *config.ReverseTunnelConfig, sshCfg *config.SSHConfig, logger *slog.Logger) *ReverseTunnel {
	return &ReverseTunnel{
		cfg:    cfg,
		sshCfg: sshCfg,
		forwards: []ForwardSpec{{
			RemotePort: cfg.RemotePort,
			TargetHost: cfg.TargetHost,
			TargetPort: cfg.LocalPort,
		}},
		logger:          logger.With("component", "tunnel"),
		tunnelLifecycle: newTunnelLifecycle(),
	}
}

// NewMulti builds a tunnel that opens N remote listeners over one SSH connection.
// cfg supplies only the connection fields (host/port/user/auth/bind_address);
// forwards supplies the per-port remote/target mapping.
func NewMulti(cfg *config.ReverseTunnelConfig, sshCfg *config.SSHConfig, forwards []ForwardSpec, logger *slog.Logger) *ReverseTunnel {
	return &ReverseTunnel{
		cfg:             cfg,
		sshCfg:          sshCfg,
		forwards:        append([]ForwardSpec(nil), forwards...),
		logger:          logger.With("component", "tunnel"),
		tunnelLifecycle: newTunnelLifecycle(),
	}
}

func (t *ReverseTunnel) Start() { t.start(t.run) }

func (t *ReverseTunnel) Stop() { t.stop() }

// RemoveForward 撤销持久转发集合和当前监听，其他转发继续使用原 SSH 连接。
// 连接建立中同样可撤销；attempt 在处理完全部初始监听前不会结束命令确认。
func (t *ReverseTunnel) RemoveForward(remotePort int) error {
	t.removeMu.Lock()
	defer t.removeMu.Unlock()
	t.forwardMu.Lock()
	retained := make([]ForwardSpec, 0, len(t.forwards))
	for _, forward := range t.forwards {
		if forward.RemotePort != remotePort {
			retained = append(retained, forward)
		}
	}
	if len(retained) == len(t.forwards) {
		t.forwardMu.Unlock()
		return nil
	}
	if t.removing == nil {
		t.removing = make(map[int]bool)
	}
	t.removing[remotePort] = true
	attempt := t.attempt
	t.forwardMu.Unlock()
	commit := func() {
		t.forwardMu.Lock()
		t.forwards = retained
		delete(t.removing, remotePort)
		t.forwardMu.Unlock()
	}
	if len(retained) == 0 {
		// 最后一个监听无需单独 CancelForward；关闭 SSH 可打断正在建立的监听。
		t.Stop()
		commit()
		return nil
	}
	if attempt == nil {
		commit()
		return nil
	}
	command := removeForwardCommand{port: remotePort, result: make(chan *forwardCloseResult, 1)}
	timer := time.NewTimer(forwardRemoveTimeout)
	defer timer.Stop()
	select {
	case attempt.commands <- command:
	case <-attempt.done:
		commit()
		return nil
	case <-timer.C:
		return fmt.Errorf("remove forward %d: timed out waiting for SSH attempt", remotePort)
	}
	var result *forwardCloseResult
	select {
	case result = <-command.result:
	case <-attempt.done:
		commit()
		return nil
	case <-timer.C:
		return fmt.Errorf("remove forward %d: waiting for cancellation result timed out", remotePort)
	}
	if result == nil {
		commit()
		return nil
	}
	select {
	case <-result.done:
		if result.err == nil {
			commit()
			return nil
		}
		if attempt.ctx.Err() != nil {
			select {
			case <-attempt.done:
				commit()
				return nil
			case <-timer.C:
				return fmt.Errorf("remove forward %d: waiting for SSH cleanup timed out", remotePort)
			}
		}
		return result.err
	case <-attempt.done:
		commit()
		return nil
	case <-timer.C:
		return fmt.Errorf("remove forward %d: cancel-tcpip-forward timed out", remotePort)
	}
}

func (t *ReverseTunnel) forwardSnapshot() []ForwardSpec {
	t.forwardMu.Lock()
	defer t.forwardMu.Unlock()
	return append([]ForwardSpec(nil), t.forwards...)
}

func (t *ReverseTunnel) attemptForwardsLocked() []ForwardSpec {
	forwards := make([]ForwardSpec, 0, len(t.forwards))
	for _, forward := range t.forwards {
		if !t.removing[forward.RemotePort] {
			forwards = append(forwards, forward)
		}
	}
	return forwards
}

func (t *ReverseTunnel) hasForward(port int) bool {
	t.forwardMu.Lock()
	defer t.forwardMu.Unlock()
	for _, forward := range t.forwards {
		if forward.RemotePort == port && !t.removing[port] {
			return true
		}
	}
	return false
}

func (t *ReverseTunnel) run() {
	interval := 1 * time.Second
	const maxInterval = 30 * time.Second

	for {
		if t.ctx.Err() != nil {
			return
		}
		err := t.connect()
		if err == nil {
			return
		}

		select {
		case <-t.ctx.Done():
			return
		default:
			t.logger.Error("reconnect failed", "error", err, "retry_interval", interval)
			if !waitRetry(t.ctx, interval) {
				return
			}
			interval *= 2
			if interval > maxInterval {
				interval = maxInterval
			}
		}
	}
}

func (t *ReverseTunnel) connect() error {
	ctx, cancel := context.WithCancel(t.ctx)
	attempt := &reverseAttempt{ctx: ctx, commands: make(chan removeForwardCommand), done: make(chan struct{})}
	// 发布 attempt 和取得初始集合必须原子完成，撤销不会漏过建立中的连接。
	t.forwardMu.Lock()
	forwards := t.attemptForwardsLocked()
	t.attempt = attempt
	t.forwardMu.Unlock()
	listeners := make(map[int]*activeForward)
	var allListeners []*activeForward
	var client *gossh.Client
	defer func() {
		// 必须先关闭 SSH，再等待 listener.Close；反过来会卡在取消监听的回复上。
		cancel()
		if client != nil {
			_ = client.Close()
		}
		for _, listener := range allListeners {
			listener.close()
		}
		for _, listener := range allListeners {
			<-listener.result.done
		}
		t.forwardMu.Lock()
		if t.attempt == attempt {
			t.attempt = nil
		}
		close(attempt.done)
		t.forwardMu.Unlock()
	}()
	if len(forwards) == 0 {
		return nil
	}
	if err := validateRemotePortPolicy(*t.cfg, forwards); err != nil {
		return err
	}
	addr := net.JoinHostPort(t.cfg.Host, strconv.Itoa(t.cfg.Port))
	clientCfg, err := clientConfig(t.cfg.User, t.cfg.Password, t.cfg.PrivateKeyFile)
	if err != nil {
		return err
	}
	pinRemoteHostKey(clientCfg, t.cfg.RemoteHostKeySHA256)
	client, err = dialSSH(ctx, addr, clientCfg)
	if err != nil {
		return fmt.Errorf("dial %s: %w", addr, err)
	}
	t.logger.Info("connected", "addr", addr, "forwards", len(forwards))
	go keepAliveMonitor(client, ctx.Done(), t.logger, func(err error) {
		t.logger.Warn("ssh keepalive failed, connection likely dead", "error", err)
		cancel()
	})
	if !t.disableRemoteCleanup && t.cfg.RemotePortPolicy == "" {
		if err := t.killRemotePortHolders(client, t.remotePorts()); err != nil {
			t.logger.Warn("failed to clear one or more remote ports", "error", err)
		}
	}

	// 普通 TCP / ssh_proxy 路径保留历史行为，Manager 仅撤销 serial_ssh。
	var proxy *ProxyBridge
	if len(forwards) == 1 && t.cfg.Mode == "ssh_proxy" {
		if t.sshCfg == nil || t.sshCfg.Auth.Type != "password" {
			return fmt.Errorf("ssh_proxy mode currently requires gateway ssh.auth.type=password")
		}
		hostKeyPEM, err := gatewayssh.LoadOrGenerateHostKeyPEM("host_key", t.logger)
		if err != nil {
			return fmt.Errorf("load gateway host key: %w", err)
		}
		proxy = NewProxyBridge(t.cfg, t.sshCfg, hostKeyPEM, t.logger)
	}
	type listenerError struct {
		port int
		err  error
	}
	errCh := make(chan listenerError, len(forwards))
	for _, spec := range forwards {
		if !t.hasForward(spec.RemotePort) {
			continue
		}
		remoteAddr := net.JoinHostPort(t.cfg.BindAddress, strconv.Itoa(spec.RemotePort))
		ln, lerr := client.Listen("tcp", remoteAddr)
		if lerr != nil && t.reclaimADB(ctx, client, spec) && ctx.Err() == nil && t.hasForward(spec.RemotePort) {
			ln, lerr = client.Listen("tcp", remoteAddr)
		}
		if lerr != nil && !t.disableRemoteCleanup && t.cfg.RemotePortPolicy == "" {
			t.logger.Warn("listen failed, retrying after clearing port", "port", spec.RemotePort, "label", spec.Label, "error", lerr)
			if !waitRetry(ctx, 500*time.Millisecond) {
				return nil
			}
			_ = t.killRemotePortHolders(client, []int{spec.RemotePort})
			if !waitRetry(ctx, 500*time.Millisecond) {
				return nil
			}
			ln, lerr = client.Listen("tcp", remoteAddr)
		}
		if lerr != nil {
			// 建立中被撤销的规则不再影响其余转发的连接。
			if !t.hasForward(spec.RemotePort) && ctx.Err() == nil {
				continue
			}
			return fmt.Errorf("remote listen on %s: %w", remoteAddr, lerr)
		}
		forwardCtx, forwardCancel := context.WithCancel(ctx)
		listener := &activeForward{ln: ln, spec: spec, ctx: forwardCtx, cancel: forwardCancel, result: &forwardCloseResult{done: make(chan struct{})}}
		listeners[spec.RemotePort] = listener
		allListeners = append(allListeners, listener)
		t.logger.Info("forwarding", "remote", remoteAddr, "mode", t.cfg.Mode, "target_host", spec.TargetHost, "target_port", spec.TargetPort, "label", spec.Label)
		listener.wg.Add(1)
		go func() {
			defer listener.wg.Done()
			for {
				remote, aerr := listener.ln.Accept()
				if aerr != nil {
					if listener.ctx.Err() == nil {
						errCh <- listenerError{port: listener.spec.RemotePort, err: aerr}
					}
					return
				}
				if listener.ctx.Err() != nil {
					_ = remote.Close()
					// 继续接收直到 Close 移除监听，避免 SSH 内部转发队列
					// 持锁发送时无人接收，阻塞取消监听和整条连接的清理。
					continue
				}
				// accept 自身一直计入 wg，取消与连接 Add/Wait 不会竞态。
				listener.wg.Add(1)
				go func() {
					defer listener.wg.Done()
					closeOnCancel := context.AfterFunc(listener.ctx, func() { _ = remote.Close() })
					defer closeOnCancel()
					if proxy != nil {
						proxy.Serve(remote)
					} else {
						t.forward(listener.ctx, remote, listener.spec)
					}
				}()
			}
		}()
	}

	sshClosed := make(chan error, 1)
	go func() { sshClosed <- client.Wait() }()
	for {
		select {
		case <-ctx.Done():
			if t.ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("ssh connection cancelled")
		case err := <-sshClosed:
			return fmt.Errorf("ssh connection closed: %v", err)
		case failure := <-errCh:
			if _, active := listeners[failure.port]; active && t.hasForward(failure.port) {
				return fmt.Errorf("remote listener %d failed: %w", failure.port, failure.err)
			}
		case command := <-attempt.commands:
			listener := listeners[command.port]
			if listener == nil {
				command.result <- nil
				continue
			}
			// 上一次取消被拒绝时，本地监听已关闭，但远端可能仍占用端口。
			// 保留对象并显式重发请求；尚未回复的请求复用，不能叠加阻塞请求。
			select {
			case <-listener.result.done:
				if listener.result.err != nil {
					result := &forwardCloseResult{done: make(chan struct{})}
					listener.result = result
					go func() {
						result.err = t.cancelRemoteForward(client, listener.spec.RemotePort)
						close(result.done)
					}()
				}
			default:
			}
			listener.close()
			// 返回同一结果对象，不为超时重试创建额外等待协程或排队请求。
			command.result <- listener.result
		}
	}
}

// tcpListener.Close 已移除本地队列，因此失败重试必须显式发送取消请求。
func (t *ReverseTunnel) cancelRemoteForward(client *gossh.Client, port int) error {
	payload := struct {
		Host string
		Port uint32
	}{t.cfg.BindAddress, uint32(port)}
	ok, _, err := client.SendRequest("cancel-tcpip-forward", true, gossh.Marshal(&payload))
	if err == nil && !ok {
		return fmt.Errorf("ssh: cancel-tcpip-forward failed")
	}
	return err
}

// remotePorts returns the remote listen ports across all forwards.
func (t *ReverseTunnel) remotePorts() []int {
	forwards := t.forwardSnapshot()
	out := make([]int, 0, len(forwards))
	for _, f := range forwards {
		out = append(out, f.RemotePort)
	}
	return out
}

// killRemotePortHolders clears residual processes holding each given remote port
// on the SSH server. A failure on one port is logged and skipped, not fatal.
func (t *ReverseTunnel) killRemotePortHolders(client *gossh.Client, ports []int) error {
	var firstErr error
	for _, p := range ports {
		port := fmt.Sprintf("%d", p)
		findCmd := fmt.Sprintf(`ss -tlnp 2>/dev/null | grep ':%s ' | grep -oP 'pid=\\K[0-9]+' | sort -u`, port)

		session, err := client.NewSession()
		if err != nil {
			t.logger.Warn("open session to find port holder failed", "port", port, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		out, err := session.CombinedOutput(findCmd)
		session.Close()
		if err != nil {
			t.logger.Warn("find remote port holder failed", "port", port, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}

		for _, pid := range strings.Fields(string(out)) {
			t.logger.Info("killing residual remote process", "port", port, "pid", pid)
			killSession, err := client.NewSession()
			if err != nil {
				t.logger.Warn("open session to kill failed", "pid", pid, "error", err)
				continue
			}
			_ = killSession.Run(fmt.Sprintf("kill %s 2>/dev/null || true", pid))
			killSession.Close()

			if !waitRetry(t.ctx, 200*time.Millisecond) {
				return t.ctx.Err()
			}
			killSession, err = client.NewSession()
			if err != nil {
				continue
			}
			_ = killSession.Run(fmt.Sprintf("kill -0 %s 2>/dev/null && kill -9 %s 2>/dev/null || true", pid, pid))
			killSession.Close()
		}
	}

	return firstErr
}

func (t *ReverseTunnel) forward(ctx context.Context, remote net.Conn, spec ForwardSpec) {
	defer remote.Close()

	targetAddr := net.JoinHostPort(spec.TargetHost, strconv.Itoa(spec.TargetPort))
	dialer := net.Dialer{Timeout: 5 * time.Second}
	local, err := dialer.DialContext(ctx, "tcp", targetAddr)
	if err != nil {
		t.logger.Error("dial target failed", "addr", targetAddr, "label", spec.Label, "error", err)
		return
	}
	defer local.Close()
	closeOnCancel := context.AfterFunc(ctx, func() { _ = local.Close(); _ = remote.Close() })
	defer closeOnCancel()

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(local, remote)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(remote, local)
		done <- struct{}{}
	}()

	<-done
}

func loadPrivateKey(path string) (gossh.Signer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read key file: %w", err)
	}
	return gossh.ParsePrivateKey(data)
}
