package serial

import (
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.bug.st/serial"

	"github.com/zisen123/serialgateway/internal/config"
)

func TestSessionOpenClose(t *testing.T) {
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	sess := NewSerialSession("COM_TEST", cfg, slog.Default())
	port := newSessionTestPort()
	var opens atomic.Int32
	sess.openPort = func(string, *serial.Mode) (serial.Port, error) {
		opens.Add(1)
		return port, nil
	}
	if err := sess.Open(); err != nil {
		t.Fatal(err)
	}
	sess.Close()
	if err := sess.Open(); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Open after Close = %v, want ErrSessionClosed", err)
	}
	if opens.Load() != 1 {
		t.Fatalf("Open after Close touched physical port: %d opens", opens.Load())
	}
	if sess.IsConnected() {
		t.Fatal("closed session is connected")
	}
	if sess.Device() != "COM_TEST" {
		t.Errorf("expected device COM_TEST, got %s", sess.Device())
	}
}

func TestSessionCloseBeforeOpen(t *testing.T) {
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	sess := NewSerialSession("COM_TEST", cfg, slog.Default())
	sess.openPort = func(string, *serial.Mode) (serial.Port, error) {
		t.Error("closed session must not open physical port")
		return nil, errors.New("unexpected open")
	}
	sess.Close()
	sess.Close()
	if err := sess.Open(); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Open after Close = %v, want ErrSessionClosed", err)
	}
}

func TestSessionCloseCancelsReconnectWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := &config.Config{}
		config.ApplyDefaults(cfg)
		cfg.Reconnect.InitialInterval = time.Hour
		sess := NewSerialSession("COM_TEST", cfg, slog.Default())
		sess.openPort = func(string, *serial.Mode) (serial.Port, error) {
			t.Error("cancelled reconnect must not open physical port")
			return nil, errors.New("unexpected open")
		}
		done := make(chan struct{})
		go func() {
			sess.reconnectLoop(sess.stopCh)
			close(done)
		}()
		synctest.Wait()
		start := time.Now()
		sess.Close()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("Close did not cancel reconnect wait")
		}
		if time.Since(start) != 0 {
			t.Fatal("reconnect waited for its timer after Close")
		}
		time.Sleep(2 * time.Hour)
		synctest.Wait()
	})
}

func TestSessionCloseStopsDisconnectedReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := &config.Config{}
		config.ApplyDefaults(cfg)
		cfg.Reconnect.InitialInterval = time.Hour
		sess := NewSerialSession("COM_TEST", cfg, slog.Default())
		var opens atomic.Int32
		sess.openPort = func(string, *serial.Mode) (serial.Port, error) {
			opens.Add(1)
			return nil, errors.New("port unavailable")
		}
		// Seed an existing connection without touching a real COM port.
		sess.port = newSessionTestPort()
		sess.connected = true
		oldStopCh := sess.stopCh
		sess.handleDisconnect(oldStopCh)
		synctest.Wait()
		sess.Close()
		synctest.Wait()
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		// A stale read error must not reset the permanently closed channel.
		sess.handleDisconnect(oldStopCh)
		if err := sess.Open(); !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("Open after reconnect cancellation = %v", err)
		}
		if opens.Load() != 0 {
			t.Fatalf("closed reconnect opened physical port %d times", opens.Load())
		}
	})
}

func TestSessionOpenFailureDoesNotStartReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := &config.Config{}
		config.ApplyDefaults(cfg)
		cfg.Reconnect.InitialInterval = time.Second
		sess := NewSerialSession("COM_TEST", cfg, slog.Default())
		defer sess.Close()
		var opens atomic.Int32
		sess.openPort = func(string, *serial.Mode) (serial.Port, error) {
			opens.Add(1)
			return nil, errors.New("port unavailable")
		}
		if err := sess.Open(); err == nil {
			t.Fatal("expected open failure")
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if opens.Load() != 1 {
			t.Fatalf("failed Open spawned reconnect workers: %d calls", opens.Load())
		}
		// One disconnect owns one worker; failed attempts must only retry there.
		sess.port = newSessionTestPort()
		sess.connected = true
		sess.handleDisconnect(sess.stopCh)
		synctest.Wait()
		for want := int32(2); want <= 4; want++ {
			time.Sleep(time.Second)
			synctest.Wait()
			if opens.Load() != want {
				t.Fatalf("reconnect attempts = %d, want %d", opens.Load(), want)
			}
		}
	})
}

func TestSessionConcurrentCloseOpen(t *testing.T) {
	for _, failOpen := range []bool{false, true} {
		name := "success"
		if failOpen {
			name = "failure"
		}
		t.Run(name, func(t *testing.T) {
			cfg := &config.Config{}
			config.ApplyDefaults(cfg)
			sess := NewSerialSession("COM_TEST", cfg, slog.Default())
			port := newSessionTestPort()
			entered, release := make(chan struct{}), make(chan struct{})
			var opens atomic.Int32
			sess.openPort = func(string, *serial.Mode) (serial.Port, error) {
				if opens.Add(1) == 1 {
					close(entered)
				}
				<-release
				if failOpen {
					return nil, errors.New("port unavailable")
				}
				return port, nil
			}
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = sess.Open()
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("Open did not enter injected opener")
			}
			for i := 0; i < 32; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					sess.Close()
					if err := sess.Open(); !errors.Is(err, ErrSessionClosed) {
						t.Errorf("Open after concurrent Close = %v", err)
					}
				}()
			}
			close(release)
			done := make(chan struct{})
			go func() { wg.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("concurrent Close/Open deadlocked")
			}
			if opens.Load() != 1 {
				t.Fatalf("closed session physically reopened: %d calls", opens.Load())
			}
			if sess.IsConnected() {
				t.Fatal("closed session is connected")
			}
			wantCloses := int32(1)
			if failOpen {
				wantCloses = 0
			}
			if port.closes.Load() != wantCloses {
				t.Fatalf("physical port closes = %d, want %d", port.closes.Load(), wantCloses)
			}
		})
	}
}

func TestSessionRecorderStillReceivesRawData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := &config.Config{}
		config.ApplyDefaults(cfg)
		sess := NewSerialSession("COM_TEST", cfg, slog.Default())
		defer sess.Close()
		port := newSessionTestPort()
		sess.openPort = func(string, *serial.Mode) (serial.Port, error) {
			return port, nil
		}
		recorder := &sessionTestRecorder{}
		sess.SetRecorder(recorder)
		if err := sess.Open(); err != nil {
			t.Fatal(err)
		}
		port.reads <- "hello\r\n"
		synctest.Wait()
		if recorder.raw != "hello\r\n" {
			t.Fatalf("recorder received %q, want unchanged raw data", recorder.raw)
		}
	})
}

// Only I/O and Close are used by the session; other serial.Port methods stay unused.
type sessionTestPort struct {
	serial.Port
	reads  chan string
	closed chan struct{}
	closes atomic.Int32
}

func newSessionTestPort() *sessionTestPort {
	return &sessionTestPort{reads: make(chan string, 1), closed: make(chan struct{})}
}

func (p *sessionTestPort) Read(buf []byte) (int, error) {
	select {
	case data := <-p.reads:
		return copy(buf, data), nil
	case <-p.closed:
		return 0, io.EOF
	}
}

func (p *sessionTestPort) Write(buf []byte) (int, error) { return len(buf), nil }

func (p *sessionTestPort) Close() error {
	if p.closes.Add(1) == 1 {
		close(p.closed)
	}
	return nil
}

type sessionTestRecorder struct{ raw string }

func (r *sessionTestRecorder) Write(data []byte) { r.raw += string(data) }

func TestSessionWriteQueue(t *testing.T) {
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	sess := NewSerialSession("COM_FAKE", cfg, slog.Default())
	ch := sess.WriteChannel()
	if ch == nil {
		t.Fatal("write channel should not be nil")
	}
}

func TestSessionBroadcastSubscriber(t *testing.T) {
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	sess := NewSerialSession("COM_FAKE", cfg, slog.Default())
	sub := sess.Subscribe()
	defer sess.Unsubscribe(sub)
	if sub == nil {
		t.Fatal("subscriber channel should not be nil")
	}
}

func TestRingBufferIntegration(t *testing.T) {
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	sess := NewSerialSession("COM_FAKE", cfg, slog.Default())
	rb := sess.RingBuffer()
	if rb == nil {
		t.Fatal("ring buffer should not be nil")
	}
	rb.Append(Entry{Seq: 1, Line: "hello", TS: time.Now(), Bytes: 5})
	entries := rb.Tail(1)
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	if entries[0].Line != "hello" {
		t.Errorf("expected line 'hello', got '%s'", entries[0].Line)
	}
}
