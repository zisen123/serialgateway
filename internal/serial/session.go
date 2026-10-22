package serial

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.bug.st/serial"

	"github.com/zisen123/serialgateway/internal/config"
)

var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]|\x1b[^[A-Za-z]?[A-Za-z]`)

// ErrSessionClosed 表示已永久关闭的会话不能再次打开。
var ErrSessionClosed = errors.New("serial session closed")

type WriteRequest struct {
	Data []byte
	Done chan error
}

type SerialSession struct {
	device   string
	baudrate int
	cfg      *config.Config
	logger   *slog.Logger

	mu        sync.Mutex
	port      serial.Port
	connected bool
	closed    bool
	openPort  func(string, *serial.Mode) (serial.Port, error)

	writeCh     chan WriteRequest
	subscribers map[chan string]struct{}
	subMu       sync.RWMutex

	ringBuffer *RingBuffer
	seqCounter int

	recorder interface{ Write([]byte) }

	stopCh chan struct{}
}

func NewSerialSession(device string, cfg *config.Config, logger *slog.Logger) *SerialSession {
	baudrate := cfg.SerialDefaults.Baudrate
	for _, p := range cfg.Ports {
		if p.Device == device && p.Baudrate != 0 {
			baudrate = p.Baudrate
		}
	}
	return &SerialSession{
		device:      device,
		baudrate:    baudrate,
		cfg:         cfg,
		logger:      logger,
		openPort:    serial.Open,
		writeCh:     make(chan WriteRequest, 64),
		subscribers: make(map[chan string]struct{}),
		ringBuffer:  NewRingBuffer(cfg.RingBuffer.MaxLines, cfg.RingBuffer.MaxBytes),
		stopCh:      make(chan struct{}),
	}
}

func (s *SerialSession) Device() string                  { return s.device }
func (s *SerialSession) WriteChannel() chan WriteRequest { return s.writeCh }
func (s *SerialSession) RingBuffer() *RingBuffer         { return s.ringBuffer }
func (s *SerialSession) Baudrate() int                   { return s.baudrate }

// SetRecorder 设置输出录制器（可选）。串口读取的原始数据将异步写入 recorder。
func (s *SerialSession) SetRecorder(r interface{ Write([]byte) }) {
	s.recorder = r
}

func (s *SerialSession) Open() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrSessionClosed
	}
	if s.connected {
		s.mu.Unlock()
		return nil
	}
	mode := &serial.Mode{
		BaudRate: s.baudrate,
		DataBits: s.cfg.SerialDefaults.ByteSize,
		Parity:   serial.NoParity,
		StopBits: serial.OneStopBit,
	}
	switch s.cfg.SerialDefaults.Parity {
	case "E":
		mode.Parity = serial.EvenParity
	case "O":
		mode.Parity = serial.OddParity
	case "M":
		mode.Parity = serial.MarkParity
	case "S":
		mode.Parity = serial.SpaceParity
	}
	switch s.cfg.SerialDefaults.StopBits {
	case 1.5:
		mode.StopBits = serial.OnePointFiveStopBits
	case 2:
		mode.StopBits = serial.TwoStopBits
	}
	p, err := s.openPort(s.device, mode)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("open %s: %w", s.device, err)
	}
	s.port = p
	s.connected = true
	stopCh := s.stopCh
	s.mu.Unlock()
	go s.readLoop(p, stopCh)
	go s.writeLoop(stopCh)
	return nil
}

func (s *SerialSession) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	close(s.stopCh)
	if s.port != nil {
		s.port.Close()
		s.port = nil
	}
	s.connected = false
}

func (s *SerialSession) IsConnected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected
}

func (s *SerialSession) Subscribe() chan string {
	ch := make(chan string, 64)
	s.subMu.Lock()
	s.subscribers[ch] = struct{}{}
	s.subMu.Unlock()
	return ch
}

func (s *SerialSession) Unsubscribe(ch chan string) {
	s.subMu.Lock()
	delete(s.subscribers, ch)
	s.subMu.Unlock()
	close(ch)
}

func (s *SerialSession) readLoop(p serial.Port, stopCh <-chan struct{}) {
	buf := make([]byte, 1024)
	lineBuf := []byte{}
	for {
		select {
		case <-stopCh:
			return
		default:
		}
		n, err := p.Read(buf)
		select {
		case <-stopCh:
			return
		default:
		}
		if err != nil {
			s.logger.Error("serial read error", "error", err)
			s.broadcast("[serial disconnected - waiting for reconnect...]\n")
			s.handleDisconnect(stopCh)
			return
		}
		if n == 0 {
			continue
		}
		s.broadcast(string(buf[:n]))
		if s.recorder != nil {
			s.recorder.Write(buf[:n])
		}
		lineBuf = append(lineBuf, buf[:n]...)
		for {
			idx := bytes.IndexByte(lineBuf, '\n')
			if idx < 0 {
				break
			}
			line := string(lineBuf[:idx])
			lineBuf = lineBuf[idx+1:]
			line = strings.TrimRight(line, "\r")
			if i := strings.LastIndex(line, "\r"); i >= 0 {
				line = line[i+1:]
			}
			line = ansiEscape.ReplaceAllString(line, "")
			s.mu.Lock()
			s.seqCounter++
			seq := s.seqCounter
			s.mu.Unlock()
			entry := Entry{
				TS:    time.Now(),
				Seq:   seq,
				Line:  line,
				Bytes: len(line),
			}
			s.ringBuffer.Append(entry)
		}
	}
}

func (s *SerialSession) writeLoop(stopCh <-chan struct{}) {
	for {
		select {
		case <-stopCh:
			return
		case req := <-s.writeCh:
			s.mu.Lock()
			if s.closed || s.stopCh != stopCh {
				s.mu.Unlock()
				return
			}
			p := s.port
			s.mu.Unlock()
			if p == nil {
				if s.cfg.Reconnect.DiscardInputOnDisconnect {
					req.Done <- fmt.Errorf("serial disconnected, input discarded")
				}
				continue
			}
			_, err := p.Write(req.Data)
			req.Done <- err
		}
	}
}

func (s *SerialSession) broadcast(msg string) {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	for ch := range s.subscribers {
		select {
		case ch <- msg:
		default:
		}
	}
}

func (s *SerialSession) handleDisconnect(stopCh <-chan struct{}) {
	s.mu.Lock()
	if s.closed || s.port == nil || s.stopCh != stopCh {
		s.mu.Unlock()
		return
	}
	s.port.Close()
	s.port = nil
	s.connected = false
	close(s.stopCh)
	s.stopCh = make(chan struct{})
	stopCh = s.stopCh
	s.mu.Unlock()
	go s.reconnectLoop(stopCh)
}

func (s *SerialSession) reconnectLoop(stopCh <-chan struct{}) {
	interval := s.cfg.Reconnect.InitialInterval
	for {
		timer := time.NewTimer(interval)
		select {
		case <-stopCh:
			timer.Stop()
			return
		case <-timer.C:
		}
		err := s.Open()
		if errors.Is(err, ErrSessionClosed) {
			return
		}
		if err == nil {
			s.broadcast("[serial reconnected]\n")
			return
		}
		s.logger.Warn("reconnect attempt failed", "error", err)
	}
}
