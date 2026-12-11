package ssh

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"sync"

	gliderssh "github.com/gliderlabs/ssh"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/serial"
)

func PortMapping(device string, cfg *config.Config) int {
	numStr := device
	if len(numStr) > 3 && numStr[:3] == "COM" {
		numStr = numStr[3:]
	}
	num, err := strconv.Atoi(numStr)
	if err != nil {
		return 0
	}
	return cfg.SSH.BasePort + num
}

type SSHServer struct {
	device   string
	sshPort  int
	cfg      *config.Config
	logger   *slog.Logger
	session  *serial.SerialSession
	server   *gliderssh.Server
	listener net.Listener
	mu       sync.Mutex
	running  bool
}

func NewSSHServer(device string, cfg *config.Config, logger *slog.Logger) (*SSHServer, error) {
	sshPort := PortMapping(device, cfg)
	if sshPort < 1 || sshPort > 65535 {
		return nil, fmt.Errorf("invalid SSH port %d for device %s: must be in 1..65535", sshPort, device)
	}
	sess := serial.NewSerialSession(device, cfg, logger.With("component", "serial"))
	srv := &SSHServer{
		device:  device,
		sshPort: sshPort,
		cfg:     cfg,
		logger:  logger,
		session: sess,
	}
	return srv, nil
}

func (s *SSHServer) Port() int                      { return s.sshPort }
func (s *SSHServer) Device() string                 { return s.device }
func (s *SSHServer) Session() *serial.SerialSession { return s.session }
func (s *SSHServer) IsRunning() bool                { s.mu.Lock(); defer s.mu.Unlock(); return s.running }

func LoadOrGenerateHostKeyPEM(keyPath string, logger *slog.Logger) ([]byte, error) {
	keyData, err := os.ReadFile(keyPath)
	if err == nil {
		logger.Info("loaded host key", "path", keyPath)
		return keyData, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read host key: %w", err)
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate host key: %w", err)
	}

	marshaled, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("marshal host key: %w", err)
	}
	pemData := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: marshaled,
	})
	if err := os.WriteFile(keyPath, pemData, 0600); err != nil {
		return nil, fmt.Errorf("save host key: %w", err)
	}
	logger.Info("generated new host key", "path", keyPath)
	return pemData, nil
}

func (s *SSHServer) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return nil
	}

	pemData, err := LoadOrGenerateHostKeyPEM("host_key", s.logger)
	if err != nil {
		return fmt.Errorf("host key: %w", err)
	}

	sshServer := &gliderssh.Server{
		Addr: net.JoinHostPort(s.cfg.SSH.BindAddress, strconv.Itoa(s.sshPort)),
	}
	if err := sshServer.SetOption(gliderssh.HostKeyPEM(pemData)); err != nil {
		return fmt.Errorf("host key option: %w", err)
	}
	if s.cfg.SSH.Auth.Type == "password" {
		sshServer.PasswordHandler = func(ctx gliderssh.Context, password string) bool {
			return password == s.cfg.SSH.Auth.Password
		}
	}
	sshServer.Handler = s.handleSession
	// 同步占用监听端口，避免启动成功后才发现端口冲突。
	rawListener, err := net.Listen("tcp", sshServer.Addr)
	if err != nil {
		return fmt.Errorf("listen on SSH port %d: %w", s.sshPort, err)
	}
	listener := newConnectionListener(rawListener)
	s.server = sshServer
	s.listener = listener
	s.running = true
	go func() {
		s.logger.Info("SSH server listening", "port", s.sshPort)
		err := sshServer.Serve(listener)
		s.mu.Lock()
		// 旧一轮 Serve 的退出不能覆盖重启后的状态。
		if s.server == sshServer {
			s.running = false
			s.server = nil
			s.listener = nil
			_ = sshServer.Close()
			s.session.Close()
		}
		s.mu.Unlock()
		if err != nil && !errors.Is(err, gliderssh.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			s.logger.Warn("SSH server stopped", "error", err)
		}
	}()
	return nil
}

func (s *SSHServer) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = false
	var err error
	// 先关闭入口及全部原始连接，覆盖尚未认证、SSH 库未登记的连接。
	if s.listener != nil {
		if closeErr := s.listener.Close(); !errors.Is(closeErr, net.ErrClosed) {
			err = closeErr
		}
		s.listener = nil
	}
	if s.server != nil {
		if closeErr := s.server.Close(); err == nil && !errors.Is(closeErr, net.ErrClosed) {
			err = closeErr
		}
		s.server = nil
	}
	s.session.Close()
	return err
}
