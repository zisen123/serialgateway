package tunnel

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

// tunnelLifecycle 串行保护 Start/Stop，并取消重试等待和活动连接。
// 主协程在创建子协程期间始终计入等待组，避免 Add/Wait 竞态。
type tunnelLifecycle struct {
	ctx     context.Context
	cancel  context.CancelFunc
	stopCh  <-chan struct{}
	mu      sync.Mutex
	started bool
	stopped bool
	wg      sync.WaitGroup
}

func newTunnelLifecycle() *tunnelLifecycle {
	ctx, cancel := context.WithCancel(context.Background())
	return &tunnelLifecycle{ctx: ctx, cancel: cancel, stopCh: ctx.Done()}
}

func (l *tunnelLifecycle) start(run func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.started || l.stopped {
		return
	}
	l.started = true
	l.wg.Add(1)
	go func() { defer l.wg.Done(); run() }()
}

func (l *tunnelLifecycle) stop() {
	l.mu.Lock()
	l.stopped = true
	l.cancel()
	l.mu.Unlock()
	l.wg.Wait()
}

func waitRetry(ctx context.Context, interval time.Duration) bool {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func clientConfig(user, password, keyPath string) (*gossh.ClientConfig, error) {
	auths := []gossh.AuthMethod{}
	if keyPath != "" {
		signer, err := loadPrivateKey(keyPath)
		if err != nil {
			return nil, fmt.Errorf("load private key: %w", err)
		}
		auths = append(auths, gossh.PublicKeys(signer))
	}
	if password != "" {
		auths = append(auths, gossh.Password(password))
	}
	if len(auths) == 0 {
		return nil, fmt.Errorf("no authentication method configured (set password or private_key_file)")
	}
	return &gossh.ClientConfig{User: user, Auth: auths, HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second}, nil
}

// DialContext 仅限制 TCP 连接；SSH banner、认证和握手还需显式 deadline
// 和取消时关闭连接。ctx 必须覆盖返回客户端的整个生命周期。
func dialSSH(ctx context.Context, addr string, cfg *gossh.ClientConfig) (*gossh.Client, error) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	closeOnCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	ownedConn := &cancelConnection{Conn: conn, stop: closeOnCancel}
	deadline := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		closeOnCancel()
		_ = conn.Close()
		return nil, err
	}
	sshConn, chans, reqs, err := gossh.NewClientConn(ownedConn, addr, cfg)
	if err != nil {
		closeOnCancel()
		_ = conn.Close()
		return nil, err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		closeOnCancel()
		_ = sshConn.Close()
		return nil, err
	}
	return gossh.NewClient(sshConn, chans, reqs), nil
}

// 客户端主动关闭时解除取消回调，避免长生命周期 context 积累失效连接。
type cancelConnection struct {
	net.Conn
	stop func() bool
}

func (c *cancelConnection) Close() error {
	c.stop()
	return c.Conn.Close()
}
