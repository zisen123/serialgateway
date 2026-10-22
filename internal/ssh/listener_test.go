package ssh

import (
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// delayedListener 模拟底层已接受连接、但包装层尚未完成登记时发生停服。
type delayedListener struct {
	conn    net.Conn
	release chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func (l *delayedListener) Accept() (net.Conn, error) {
	<-l.release
	return l.conn, nil
}

func (l *delayedListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *delayedListener) Addr() net.Addr { return &net.TCPAddr{} }

func assertPeerClosed(t *testing.T, conn net.Conn) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	var buf [1]byte
	n, err := conn.Read(buf[:])
	if n != 0 || err == nil {
		t.Fatalf("peer must be closed: n=%d error=%v", n, err)
	}
	if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
		t.Fatalf("peer remained open until the read deadline: %v", err)
	}
}

func TestConnectionListenerCloseRejectsLateAccept(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	raw := &delayedListener{conn: server, release: make(chan struct{}), closed: make(chan struct{})}
	listener := newConnectionListener(raw)
	result := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if conn != nil {
			_ = conn.Close()
		}
		result <- err
	}()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	close(raw.release)
	select {
	case err := <-result:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("late Accept should return net.ErrClosed: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("late Accept did not return")
	}
	assertPeerClosed(t, client)
}

func TestConnectionListenerCloseClosesTrackedConnections(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	raw := &delayedListener{conn: server, release: make(chan struct{}), closed: make(chan struct{})}
	close(raw.release)
	listener := newConnectionListener(raw)
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	listener.mu.Lock()
	count := len(listener.conns)
	listener.mu.Unlock()
	if count != 1 {
		t.Fatalf("tracked connections=%d", count)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	assertPeerClosed(t, client)
	listener.mu.Lock()
	count = len(listener.conns)
	listener.mu.Unlock()
	if count != 0 {
		t.Fatalf("closed connections must be removed: %d", count)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTrackedConnectionCloseUnregisters(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	raw := &delayedListener{conn: server, release: make(chan struct{}), closed: make(chan struct{})}
	close(raw.release)
	listener := newConnectionListener(raw)
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	listener.mu.Lock()
	count := len(listener.conns)
	listener.mu.Unlock()
	if count != 0 {
		t.Fatalf("connection Close must unregister: %d", count)
	}
	var buf [1]byte
	if _, err := client.Read(buf[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("closed pipe should return EOF: %v", err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestConnectionListenerConcurrentClose(t *testing.T) {
	server, client := net.Pipe()
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	raw := &delayedListener{conn: server, release: make(chan struct{}), closed: make(chan struct{})}
	close(raw.release)
	listener := newConnectionListener(raw)
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			if worker%2 == 0 {
				if err := listener.Close(); err != nil {
					t.Errorf("listener Close: %v", err)
				}
			} else if err := conn.Close(); err != nil {
				t.Errorf("connection Close: %v", err)
			}
		}(i)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent listener/connection Close deadlocked")
	}
	assertPeerClosed(t, client)
}
