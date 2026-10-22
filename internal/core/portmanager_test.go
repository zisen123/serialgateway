package core

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/ssh"
)

func TestNewPortManager(t *testing.T) {
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	pm := NewPortManager(cfg, slog.Default())
	if pm == nil {
		t.Fatal("PortManager should not be nil")
	}
}

func portManagerTestConfig(t *testing.T) (*config.Config, *slog.Logger) {
	t.Helper()
	t.Chdir(t.TempDir())
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := ssh.LoadOrGenerateHostKeyPEM("host_key", logger); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.SSH.BasePort = listener.Addr().(*net.TCPAddr).Port - 1
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.FileRecording.OutputDir = filepath.Join(t.TempDir(), "logs")
	return cfg, logger
}

func newTestPortManager(t *testing.T, cfg *config.Config, logger *slog.Logger) *PortManager {
	t.Helper()
	pm := NewPortManager(cfg, logger)
	t.Cleanup(pm.Shutdown)
	return pm
}

func TestStartupConfiguredPorts(t *testing.T) {
	cfg, logger := portManagerTestConfig(t)
	port := config.PortConfig{Device: "COM1", Baudrate: 9600}
	cfg.Ports = []config.PortConfig{port}
	pm := newTestPortManager(t, cfg, logger)
	if err := pm.AutoStart(); err != nil {
		t.Fatal(err)
	}
	srv := pm.GetServer(port.Device)
	if srv == nil || !srv.IsRunning() {
		t.Fatal("configured mapping should be running")
	}
	if srv.Session().Baudrate() != port.Baudrate {
		t.Fatalf("baudrate=%d, want %d", srv.Session().Baudrate(), port.Baudrate)
	}
	if srv.Session().IsConnected() {
		t.Fatal("AutoStart must not open a real serial port")
	}
	rec := pm.recorders[port.Device]
	if rec == nil {
		t.Fatal("AutoStart should create a recorder")
	}
	if err := pm.AutoStart(); err != nil {
		t.Fatal(err)
	}
	if len(pm.Mappings()) != 1 || pm.recorders[port.Device] != rec {
		t.Fatal("repeated AutoStart must preserve the mapping and recorder")
	}
}

func TestAutoStart(t *testing.T) {
	cfg, logger := portManagerTestConfig(t)
	pm := newTestPortManager(t, cfg, logger)
	if err := pm.AutoStart(); err != nil {
		t.Fatal(err)
	}
	if len(pm.Mappings()) != 0 {
		t.Fatal("empty config must not create mappings")
	}
}

func TestAddConfiguredPortUsesSnapshotBaudrate(t *testing.T) {
	cfg, logger := portManagerTestConfig(t)
	pm := newTestPortManager(t, cfg, logger)
	updated := *cfg
	port := config.PortConfig{Device: "COM1", Baudrate: 57600}
	updated.Ports = []config.PortConfig{port}
	updated.SSH.Auth.PublicKeys = []string{"original key"}
	updated.ReverseTunnels = []config.ReverseTunnelConfig{{Host: "original host"}}
	srv, err := pm.AddConfiguredPort(port, &updated)
	if err != nil {
		t.Fatal(err)
	}
	updated.Ports[0].Baudrate = 1200
	updated.SSH.Auth.PublicKeys[0] = "changed key"
	updated.ReverseTunnels[0].Host = "changed host"
	updated.SerialDefaults.Baudrate = 2400
	if srv.Session().Baudrate() != port.Baudrate {
		t.Fatalf("baudrate=%d, want %d", srv.Session().Baudrate(), port.Baudrate)
	}
	if len(pm.cfg.Ports) != 0 {
		t.Fatal("configured addition must not change the manager config")
	}
	mappings := pm.Mappings()
	if len(mappings) != 1 {
		t.Fatalf("mappings=%v", mappings)
	}
	m := mappings[0]
	if m["baudrate"] != port.Baudrate || m["status"] != "active" || m["connections"] != 0 || m["connected"] != false {
		t.Fatalf("incomplete mapping snapshot: %v", m)
	}
	if err := pm.RemoveMapping(port.Device); err != nil {
		t.Fatal(err)
	}
	if m["baudrate"] != port.Baudrate || m["status"] != "active" {
		t.Fatal("returned mapping snapshot must survive removal")
	}
}

func TestAddMappingAndUpdateConfigSnapshot(t *testing.T) {
	cfg, logger := portManagerTestConfig(t)
	cfg.Ports = []config.PortConfig{{Device: "COM1", Baudrate: 9600}}
	pm := newTestPortManager(t, cfg, logger)
	cfg.Ports[0].Baudrate = 1200
	srv, err := pm.AddMapping("COM1")
	if err != nil {
		t.Fatal(err)
	}
	if srv.Session().Baudrate() != 9600 {
		t.Fatal("constructor must copy the initial config")
	}
	if err := pm.RemoveMapping("COM1"); err != nil {
		t.Fatal(err)
	}
	cfg.Ports[0].Baudrate = 19200
	pm.UpdateConfig(cfg)
	cfg.Ports[0].Baudrate = 4800
	cfg.SSH.BasePort = -10
	srv, err = pm.AddMapping("COM1")
	if err != nil {
		t.Fatal(err)
	}
	if srv.Session().Baudrate() != 19200 {
		t.Fatalf("updated snapshot baudrate=%d", srv.Session().Baudrate())
	}
	if len(pm.recorders) != 0 {
		t.Fatal("ordinary mappings must not create recorders")
	}
	if _, err := os.Stat(cfg.FileRecording.OutputDir); !os.IsNotExist(err) {
		t.Fatalf("ordinary mapping should not create a log directory: %v", err)
	}
}

func TestAddConfiguredPortDuplicate(t *testing.T) {
	cfg, logger := portManagerTestConfig(t)
	port := config.PortConfig{Device: "COM1", Baudrate: 9600}
	cfg.Ports = []config.PortConfig{port}
	pm := newTestPortManager(t, cfg, logger)
	srv, err := pm.AddConfiguredPort(port, cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := pm.recorders[port.Device]
	if duplicate, err := pm.AddConfiguredPort(port, cfg); err == nil || duplicate != nil {
		t.Fatal("duplicate configured mapping must fail")
	}
	if duplicate, err := pm.AddMapping(port.Device); err == nil || duplicate != nil {
		t.Fatal("duplicate ordinary mapping must fail")
	}
	if pm.GetServer(port.Device) != srv || pm.recorders[port.Device] != rec {
		t.Fatal("duplicate request must preserve the original mapping")
	}
}

func TestMappingListenFailureDoesNotPublish(t *testing.T) {
	for _, configured := range []bool{false, true} {
		t.Run(strconv.FormatBool(configured), func(t *testing.T) {
			cfg, logger := portManagerTestConfig(t)
			occupied, err := net.Listen("tcp", ":0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = occupied.Close() })
			cfg.SSH.BasePort = occupied.Addr().(*net.TCPAddr).Port - 1
			port := config.PortConfig{Device: "COM1", Baudrate: 9600}
			cfg.Ports = []config.PortConfig{port}
			pm := newTestPortManager(t, cfg, logger)
			if configured {
				_, err = pm.AddConfiguredPort(port, cfg)
			} else {
				_, err = pm.AddMapping(port.Device)
			}
			if err == nil {
				t.Fatal("occupied listening port must return an error")
			}
			if pm.GetServer(port.Device) != nil || len(pm.Mappings()) != 0 || len(pm.recorders) != 0 {
				t.Fatal("failed Start must not publish any resources")
			}
			if !configured {
				if _, err := os.Stat(cfg.FileRecording.OutputDir); !os.IsNotExist(err) {
					t.Fatalf("ordinary mapping must not create a recorder: %v", err)
				}
			}
		})
	}
}

func TestRecorderFailureStopsServer(t *testing.T) {
	cfg, logger := portManagerTestConfig(t)
	if err := os.WriteFile(cfg.FileRecording.OutputDir, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	port := config.PortConfig{Device: "COM1", Baudrate: 9600}
	cfg.Ports = []config.PortConfig{port}
	pm := newTestPortManager(t, cfg, logger)
	if srv, err := pm.AddConfiguredPort(port, cfg); err == nil || srv != nil {
		t.Fatal("recorder failure must return an error and no server")
	}
	if len(pm.Mappings()) != 0 || len(pm.recorders) != 0 {
		t.Fatal("recorder failure must not publish a mapping")
	}
	if err := pm.AutoStart(); err != nil {
		t.Fatal(err)
	}
	if len(pm.Mappings()) != 0 || len(pm.recorders) != 0 {
		t.Fatal("AutoStart must use the same recorder failure cleanup")
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(cfg.SSH.BasePort+1)))
	if err != nil {
		t.Fatalf("recorder failure must release the SSH listener: %v", err)
	}
	_ = listener.Close()
	if err := os.Remove(cfg.FileRecording.OutputDir); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.AddConfiguredPort(port, cfg); err != nil {
		t.Fatalf("retry after recorder failure: %v", err)
	}
}

func TestRemoveMappingStopsAndDeletesRecorder(t *testing.T) {
	cfg, logger := portManagerTestConfig(t)
	port := config.PortConfig{Device: "COM1", Baudrate: 9600}
	cfg.Ports = []config.PortConfig{port}
	pm := newTestPortManager(t, cfg, logger)
	srv, err := pm.AddConfiguredPort(port, cfg)
	if err != nil {
		t.Fatal(err)
	}
	rec := pm.recorders[port.Device]
	data := "queued recorder output\n"
	rec.Write([]byte(data))
	if err := pm.RemoveMapping(port.Device); err != nil {
		t.Fatal(err)
	}
	if srv.IsRunning() || pm.GetServer(port.Device) != nil || len(pm.recorders) != 0 {
		t.Fatal("RemoveMapping must stop the server and remove its recorder")
	}
	logPath := filepath.Join(cfg.FileRecording.OutputDir, port.Device)
	got, err := os.ReadFile(logPath)
	if err != nil || string(got) != data {
		t.Fatalf("RemoveMapping must drain queued data before returning: data=%q error=%v", got, err)
	}
	// 删除返回后立即改名并重添同名录制器，旧句柄不可再写入或剪裁文件。
	archivedPath := logPath + ".removed"
	if err := os.Rename(logPath, archivedPath); err != nil {
		t.Fatalf("RemoveMapping must close the file before returning: %v", err)
	}
	if _, err := pm.AddConfiguredPort(port, cfg); err != nil {
		t.Fatalf("immediate re-add failed: %v", err)
	}
	if pm.recorders[port.Device] == rec {
		t.Fatal("re-add must create a new recorder")
	}
	pm.recorders[port.Device].Write([]byte("new recorder output\n"))
	rec.Write([]byte("after removal\n"))
	if err := pm.RemoveMapping(port.Device); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(logPath)
	if err != nil || string(got) != "new recorder output\n" {
		t.Fatalf("re-added recorder must write only its own data: data=%q error=%v", got, err)
	}
	got, err = os.ReadFile(archivedPath)
	if err != nil || string(got) != data {
		t.Fatalf("removed recorder must stop writing: data=%q error=%v", got, err)
	}
	if err := pm.RemoveMapping(port.Device); !errors.Is(err, ErrMappingNotFound) {
		t.Fatalf("removing an absent mapping must return ErrMappingNotFound: %v", err)
	}
	pm.Shutdown()
	pm.Shutdown()
}

func TestRemoveMappingNotFound(t *testing.T) {
	cfg := &config.Config{}
	config.ApplyDefaults(cfg)
	pm := newTestPortManager(t, cfg, slog.Default())
	err := pm.RemoveMapping("COM1")
	if !errors.Is(err, ErrMappingNotFound) {
		t.Fatalf("missing mapping must return ErrMappingNotFound: %v", err)
	}
	if !errors.Is(fmt.Errorf("remove failed: %w", err), ErrMappingNotFound) {
		t.Fatal("ErrMappingNotFound must survive wrapping")
	}
	if len(pm.Mappings()) != 0 || len(pm.recorders) != 0 {
		t.Fatal("removing an absent mapping must not create resources")
	}
}

func TestPortManagerConcurrentOperations(t *testing.T) {
	cfg, logger := portManagerTestConfig(t)
	port := config.PortConfig{Device: "COM1", Baudrate: 9600}
	cfg.Ports = []config.PortConfig{port}
	pm := newTestPortManager(t, cfg, logger)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				switch worker {
				case 0:
					_, _ = pm.AddConfiguredPort(port, cfg)
				case 1:
					_, _ = pm.AddMapping(port.Device)
				case 2:
					_ = pm.AutoStart()
				case 3:
					_ = pm.RemoveMapping(port.Device)
				case 4:
					pm.UpdateConfig(cfg)
				case 5:
					pm.Shutdown()
				}
				_ = pm.Mappings()
				_ = pm.GetServer(port.Device)
			}
		}(i)
	}
	wg.Wait()
	pm.Shutdown()
	if len(pm.Mappings()) != 0 || len(pm.recorders) != 0 {
		t.Fatal("Shutdown must clean all resources")
	}
}

func TestConcurrentConfiguredPortDuplicate(t *testing.T) {
	cfg, logger := portManagerTestConfig(t)
	port := config.PortConfig{Device: "COM1", Baudrate: 9600}
	cfg.Ports = []config.PortConfig{port}
	pm := newTestPortManager(t, cfg, logger)
	var successes atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := pm.AddConfiguredPort(port, cfg); err == nil {
				successes.Add(1)
			}
		}()
	}
	wg.Wait()
	if successes.Load() != 1 || len(pm.Mappings()) != 1 || len(pm.recorders) != 1 {
		t.Fatalf("duplicate requests: successes=%d mappings=%d recorders=%d", successes.Load(), len(pm.Mappings()), len(pm.recorders))
	}
}
