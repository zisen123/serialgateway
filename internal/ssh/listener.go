package ssh

import (
	"net"
	"sync"
)

// connectionListener 从 Accept 起跟踪连接，包含尚未完成 SSH 认证的连接。
// 底层 SSH 库只跟踪认证成功的连接，不能单独承担停服时的连接清理。
type connectionListener struct {
	net.Listener
	mu        sync.Mutex
	closed    bool
	conns     map[*trackedConn]struct{}
	closeOnce sync.Once
	closeErr  error
}

func newConnectionListener(listener net.Listener) *connectionListener {
	return &connectionListener{
		Listener: listener,
		conns:    make(map[*trackedConn]struct{}),
	}
}

func (l *connectionListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	tracked := &trackedConn{Conn: conn, listener: l}
	l.conns[tracked] = struct{}{}
	l.mu.Unlock()
	return tracked, nil
}

func (l *connectionListener) Close() error {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.closed = true
		conns := make([]*trackedConn, 0, len(l.conns))
		for conn := range l.conns {
			conns = append(conns, conn)
		}
		l.mu.Unlock()
		// 先禁止新的 Accept，再关闭现有连接；不持锁调用 Close，避免回调死锁。
		l.closeErr = l.Listener.Close()
		for _, conn := range conns {
			_ = conn.Close()
		}
	})
	return l.closeErr
}

type trackedConn struct {
	net.Conn
	listener  *connectionListener
	closeOnce sync.Once
	closeErr  error
}

func (c *trackedConn) Close() error {
	c.closeOnce.Do(func() {
		c.closeErr = c.Conn.Close()
		c.listener.mu.Lock()
		delete(c.listener.conns, c)
		c.listener.mu.Unlock()
	})
	return c.closeErr
}
