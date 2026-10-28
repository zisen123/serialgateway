package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/serial"
	"github.com/zisen123/serialgateway/internal/tunnel"
)

var discoveryPortCursor atomic.Uint32

func discoveryTestRuntime(t *testing.T) (*Runtime, *config.Config) {
	t.Helper()
	cfg, logger := portManagerTestConfig(t)
	// 从非 ephemeral 区间预留 COM1..COM4，避免反向 SSH 客户端 TIME_WAIT 冲突。
	available := false
	for attempt := 0; attempt < 2500; attempt++ {
		first := 20000 + int((discoveryPortCursor.Add(4)-4)%10000)
		base := first - 1
		var listeners []net.Listener
		ok := true
		for number := 1; number <= 4; number++ {
			ln, err := net.Listen("tcp", fmt.Sprintf(":%d", base+number))
			if err != nil {
				ok = false
				break
			}
			listeners = append(listeners, ln)
		}
		for _, ln := range listeners {
			_ = ln.Close()
		}
		if ok {
			cfg.SSH.BasePort = base
			available = true
			break
		}
	}
	if !available {
		t.Fatal("no four consecutive discovery test ports available in 20000..29999")
	}
	cfg.SerialDiscovery.Enabled = true
	cfg.SerialDiscovery.ScanInterval = 5 * time.Millisecond
	pm := NewPortManager(cfg, logger)
	rt := NewRuntime(cfg, pm, tunnel.NewManager(logger))
	// 所有测试均使用 mock 枚举，未注入时返回空列表而非访问系统 COM。
	rt.listPorts = func() ([]serial.PortInfo, error) { return nil, nil }
	t.Cleanup(rt.Shutdown)
	return rt, cfg
}

func runTestDiscovery(t *testing.T, rt *Runtime) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); rt.RunDiscovery(ctx) }()
	t.Cleanup(func() { cancel(); waitDiscoveryDone(t, done) })
	return cancel, done
}

func waitDiscoveryDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("discovery did not stop")
	}
}

func waitDiscovery(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		if condition() {
			return
		}
		select {
		case <-deadline.C:
			t.Fatal("discovery condition timed out")
		case <-tick.C:
		}
	}
}

func TestDiscoveryDisabledDoesNotEnumerate(t *testing.T) {
	rt, _ := discoveryTestRuntime(t)
	rt.cfg.SerialDiscovery.Enabled = false
	rt.listPorts = func() ([]serial.PortInfo, error) {
		t.Error("disabled discovery enumerated system devices")
		return nil, nil
	}
	_, done := runTestDiscovery(t, rt)
	waitDiscoveryDone(t, done)
	if len(rt.Config().Ports) != 0 || len(rt.pm.Mappings()) != 0 {
		t.Fatal("disabled discovery created resources")
	}
}

func TestDiscoveryStartupPeriodicAndUnplugPreservesMapping(t *testing.T) {
	rt, _ := discoveryTestRuntime(t)
	var scans atomic.Int32
	rt.listPorts = func() ([]serial.PortInfo, error) {
		switch scans.Add(1) {
		case 1:
			return []serial.PortInfo{{Device: "COM1"}}, nil
		case 2:
			return []serial.PortInfo{{Device: "COM1"}, {Device: "COM2"}}, nil
		default:
			return nil, nil // 模拟两设备拔出。
		}
	}
	cancel, done := runTestDiscovery(t, rt)
	waitDiscovery(t, func() bool { return scans.Load() >= 4 && rt.pm.GetServer("COM2") != nil })
	cancel()
	waitDiscoveryDone(t, done)
	if len(rt.Config().Ports) != 2 || len(rt.pm.Mappings()) != 2 {
		t.Fatal("startup/periodic scan failed or unplug removed mapping")
	}
	for _, device := range []string{"COM1", "COM2"} {
		srv := rt.pm.GetServer(device)
		if srv == nil || !srv.IsRunning() || srv.Session().IsConnected() || rt.pm.recorders[device] == nil {
			t.Fatalf("discovery must start SSH/recorder without opening COM: %s", device)
		}
	}
}

func TestDiscoveryStartupDoesNotWaitForInterval(t *testing.T) {
	rt, _ := discoveryTestRuntime(t)
	rt.cfg.SerialDiscovery.ScanInterval = time.Hour
	rt.listPorts = func() ([]serial.PortInfo, error) { return []serial.PortInfo{{Device: "COM1"}}, nil }
	runTestDiscovery(t, rt)
	waitDiscovery(t, func() bool { return rt.pm.GetServer("COM1") != nil })
}

func TestDiscoveryFiltersCanonicalCOMAndExactExclude(t *testing.T) {
	rt, _ := discoveryTestRuntime(t)
	rt.cfg.SerialDiscovery.Exclude = []string{"com2", "COM01", "COM*"}
	rt.listPorts = func() ([]serial.PortInfo, error) {
		return []serial.PortInfo{
			{Device: "com1"}, {Device: "COM1"}, {Device: "COM2"},
			{Device: "COM0"}, {Device: "COM01"}, {Device: "COM+3"},
			{Device: " COM3"}, {Device: "COM3 "}, {Device: "COM-1"}, {Device: "COM"},
			{Device: "3"}, {Device: "/dev/ttyUSB0"}, {Device: `\\.\COM3`},
			{Device: "COM999999999999999999999999999999999"}, {Device: "COM65536"},
		}, nil
	}
	cancel, done := runTestDiscovery(t, rt)
	waitDiscovery(t, func() bool { return rt.pm.GetServer("COM1") != nil })
	cancel()
	waitDiscoveryDone(t, done)
	if len(rt.pm.Mappings()) != 1 || !reflect.DeepEqual(rt.Config().Ports, []config.PortConfig{{Device: "COM1", Baudrate: 115200}}) {
		t.Fatalf("noncanonical/excluded device accepted: %+v", rt.Config().Ports)
	}
}

func TestDiscoveryDefaultsAndConfiguredBaudratePriority(t *testing.T) {
	rt, cfg := discoveryTestRuntime(t)
	cfg.SerialDefaults.Baudrate = 19200
	cfg.Ports = []config.PortConfig{{Device: "COM1", Baudrate: 57600}, {Device: "COM2"}}
	cfg.SerialDiscovery.Exclude = []string{"com1", "COM2"} // 显式配置仍优先重试。
	rt.cfg = config.Clone(cfg)
	rt.pm.UpdateConfig(cfg)
	rt.discoverPorts(context.Background(), []serial.PortInfo{{Device: "COM1"}, {Device: "COM2"}, {Device: "COM3"}})
	for device, baudrate := range map[string]int{"COM1": 57600, "COM2": 19200, "COM3": 19200} {
		srv := rt.pm.GetServer(device)
		if srv == nil || srv.Session().Baudrate() != baudrate {
			t.Fatalf("%s baudrate: want %d", device, baudrate)
		}
	}
	old := rt.pm.GetServer("COM1")
	rt.discoverPorts(context.Background(), []serial.PortInfo{{Device: "COM1"}})
	if rt.pm.GetServer("COM1") != old {
		t.Fatal("discovery replaced configured mapping")
	}
}

func TestDiscoveryBindFailureIsolatedAndRetried(t *testing.T) {
	rt, cfg := discoveryTestRuntime(t)
	occupied, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.SSH.BasePort+1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = occupied.Close() })
	cfg.Ports = []config.PortConfig{{Device: "COM1", Baudrate: 9600}}
	cfg.SerialDiscovery.Exclude = []string{"com1"}
	rt.cfg = config.Clone(cfg)
	rt.pm.UpdateConfig(cfg)
	_ = rt.pm.AutoStart() // 启动失败的显式项也不能阻挡其它发现设备。
	var scans atomic.Int32
	rt.listPorts = func() ([]serial.PortInfo, error) {
		scans.Add(1)
		return []serial.PortInfo{{Device: "COM1"}, {Device: "COM2"}}, nil
	}
	cancel, done := runTestDiscovery(t, rt)
	waitDiscovery(t, func() bool { return scans.Load() >= 2 && rt.pm.GetServer("COM2") != nil })
	if rt.pm.GetServer("COM1") != nil {
		t.Fatal("occupied listener published mapping")
	}
	old := rt.pm.GetServer("COM2")
	_ = occupied.Close()
	waitDiscovery(t, func() bool { return rt.pm.GetServer("COM1") != nil })
	cancel()
	waitDiscoveryDone(t, done)
	if rt.pm.GetServer("COM2") != old || rt.pm.GetServer("COM1").Session().Baudrate() != 9600 {
		t.Fatal("retry replaced successful device or lost explicit baudrate")
	}
}

func TestDiscoveryRecorderFailureIsolatedAndRetried(t *testing.T) {
	rt, cfg := discoveryTestRuntime(t)
	bad := filepath.Join(cfg.FileRecording.OutputDir, "COM1")
	if err := os.MkdirAll(bad, 0700); err != nil {
		t.Fatal(err)
	}
	ports := []serial.PortInfo{{Device: "COM1"}, {Device: "COM2"}}
	rt.discoverPorts(context.Background(), ports)
	if rt.pm.GetServer("COM1") != nil || rt.pm.GetServer("COM2") == nil || len(rt.Config().Ports) != 1 {
		t.Fatal("recorder failure must be isolated and not committed")
	}
	if err := os.Remove(bad); err != nil {
		t.Fatal(err)
	}
	rt.discoverPorts(context.Background(), ports)
	if rt.pm.GetServer("COM1") == nil || len(rt.Config().Ports) != 2 {
		t.Fatal("recorder failure did not retry")
	}
}

func TestDiscoveryEnumerationFailureRetries(t *testing.T) {
	rt, _ := discoveryTestRuntime(t)
	var scans atomic.Int32
	rt.listPorts = func() ([]serial.PortInfo, error) {
		if scans.Add(1) == 1 {
			return []serial.PortInfo{{Device: "COM1"}}, errors.New("mock enumeration failed")
		}
		return []serial.PortInfo{{Device: "COM2"}}, nil
	}
	runTestDiscovery(t, rt)
	waitDiscovery(t, func() bool { return rt.pm.GetServer("COM2") != nil })
	if rt.pm.GetServer("COM1") != nil {
		t.Fatal("failed enumeration results must not be applied")
	}
}

func TestDiscoveryDeleteSuppressionAndExplicitReadd(t *testing.T) {
	for _, method := range []string{"mapping", "reload", "config"} {
		t.Run(method, func(t *testing.T) {
			rt, _ := discoveryTestRuntime(t)
			ports := []serial.PortInfo{{Device: "COM1"}}
			rt.discoverPorts(context.Background(), ports)
			if err := rt.RemoveMapping("COM1"); err != nil {
				t.Fatal(err)
			}
			// 拔出/重新插入与重复扫描都保留抑制。
			rt.discoverPorts(context.Background(), nil)
			rt.discoverPorts(context.Background(), ports)
			if rt.pm.GetServer("COM1") != nil || len(rt.Config().Ports) != 0 || !rt.suppressed["COM1"] {
				t.Fatal("manually deleted mapping revived")
			}
			var err error
			switch method {
			case "mapping":
				_, err = rt.AddMapping("COM1")
			case "reload":
				_, err = rt.Apply(Additions{Ports: []config.PortConfig{{Device: "COM1"}}})
			case "config":
				cfg := rt.Config()
				cfg.Ports = []config.PortConfig{{Device: "COM1"}}
				_, err = rt.ApplyConfig(cfg)
			}
			if err != nil || rt.suppressed["COM1"] || rt.pm.GetServer("COM1") == nil {
				t.Fatalf("explicit re-add must clear suppression: %v", err)
			}
			// 模拟映射意外失去，显式重添已经解除抑制，下一轮允许恢复。
			if err := rt.pm.RemoveMapping("COM1"); err != nil {
				t.Fatal(err)
			}
			rt.discoverPorts(context.Background(), ports)
			if rt.pm.GetServer("COM1") == nil || rt.pm.recorders["COM1"] == nil {
				t.Fatal("explicit re-add did not re-enable future discovery")
			}
		})
	}
}

func TestDiscoveryFailedReaddPreservesSuppression(t *testing.T) {
	rt, cfg := discoveryTestRuntime(t)
	rt.discoverPorts(context.Background(), []serial.PortInfo{{Device: "COM1"}})
	if err := rt.RemoveMapping("COM1"); err != nil {
		t.Fatal(err)
	}
	occupied, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.SSH.BasePort+1))
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	if _, err := rt.Apply(Additions{Ports: []config.PortConfig{{Device: "COM1"}}}); err == nil || !rt.suppressed["COM1"] {
		t.Fatal("failed explicit request cleared suppression")
	}
	_ = occupied.Close()
	rt.discoverPorts(context.Background(), []serial.PortInfo{{Device: "COM1"}})
	if rt.pm.GetServer("COM1") != nil {
		t.Fatal("failed explicit re-add enabled discovery")
	}
	if err := rt.RemoveMapping("COM2"); !errors.Is(err, ErrMappingNotFound) || rt.suppressed["COM2"] {
		t.Fatal("nonexistent DELETE must not suppress undiscovered device")
	}
	rt.discoverPorts(context.Background(), []serial.PortInfo{{Device: "COM2"}})
	if rt.pm.GetServer("COM2") == nil {
		t.Fatal("nonexistent DELETE suppressed future discovery")
	}
}

func TestDiscoveryDeleteRacesWithEnumeration(t *testing.T) {
	rt, _ := discoveryTestRuntime(t)
	rt.discoverPorts(context.Background(), []serial.PortInfo{{Device: "COM1"}})
	entered, release := make(chan struct{}), make(chan struct{})
	rt.listPorts = func() ([]serial.PortInfo, error) {
		close(entered)
		<-release
		return []serial.PortInfo{{Device: "COM1"}, {Device: "COM2"}}, nil
	}
	rt.cfg.SerialDiscovery.ScanInterval = time.Hour
	runTestDiscovery(t, rt)
	waitDiscoveryDone(t, entered)
	if err := rt.RemoveMapping("COM1"); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitDiscovery(t, func() bool { return rt.pm.GetServer("COM2") != nil })
	if rt.pm.GetServer("COM1") != nil {
		t.Fatal("enumeration begun before DELETE revived deleted mapping")
	}
}

func TestDiscoveryConcurrentDeleteApplyAndShutdown(t *testing.T) {
	rt, _ := discoveryTestRuntime(t)
	var wg sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				switch worker {
				case 0:
					rt.discoverPorts(context.Background(), []serial.PortInfo{{Device: "COM1"}})
				case 1:
					_ = rt.RemoveMapping("COM1")
				case 2:
					_, _ = rt.Apply(Additions{Ports: []config.PortConfig{{Device: "COM1"}}})
				case 3:
					_ = rt.Config()
					if i == 5 {
						rt.Shutdown()
					}
				}
			}
		}(worker)
	}
	wg.Wait()
	rt.Shutdown()
	rt.discoverPorts(context.Background(), []serial.PortInfo{{Device: "COM2"}})
	if len(rt.pm.Mappings()) != 0 {
		t.Fatal("shutdown runtime revived mappings")
	}
}

func TestDiscoveryCancellationAndShutdownDoNotWaitForEnumeration(t *testing.T) {
	for _, stop := range []string{"context", "shutdown"} {
		t.Run(stop, func(t *testing.T) {
			rt, _ := discoveryTestRuntime(t)
			entered, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var scans atomic.Int32
			rt.listPorts = func() ([]serial.PortInfo, error) {
				scans.Add(1)
				close(entered)
				<-release
				defer close(returned)
				return []serial.PortInfo{{Device: "COM1"}}, nil
			}
			cancel, done := runTestDiscovery(t, rt)
			waitDiscoveryDone(t, entered)
			if stop == "context" {
				cancel()
			} else {
				rt.Shutdown()
			}
			waitDiscoveryDone(t, done) // 必须在未释放枚举前返回。
			close(release)
			waitDiscoveryDone(t, returned)
			if len(rt.pm.Mappings()) != 0 || scans.Load() != 1 {
				t.Fatal("canceled enumeration created mappings or overlapped scans")
			}
		})
	}
}

func TestDiscoveryPreCanceledAndStoppedDoNotEnumerate(t *testing.T) {
	for _, stop := range []string{"context", "shutdown"} {
		t.Run(stop, func(t *testing.T) {
			rt, _ := discoveryTestRuntime(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rt.listPorts = func() ([]serial.PortInfo, error) {
				t.Error("stopped discovery enumerated")
				return nil, nil
			}
			if stop == "context" {
				cancel()
			} else {
				rt.Shutdown()
			}
			rt.RunDiscovery(ctx)
		})
	}
}

func TestDiscoveryRepeatedRunDoesNotOverlapEnumeration(t *testing.T) {
	rt, _ := discoveryTestRuntime(t)
	entered, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var scans atomic.Int32
	rt.listPorts = func() ([]serial.PortInfo, error) {
		scans.Add(1)
		close(entered)
		<-release
		defer close(returned)
		return nil, nil
	}
	cancel, done := runTestDiscovery(t, rt)
	waitDiscoveryDone(t, entered)
	secondDone := make(chan struct{})
	go func() { defer close(secondDone); rt.RunDiscovery(context.Background()) }()
	waitDiscoveryDone(t, secondDone)
	cancel()
	waitDiscoveryDone(t, done)
	// 已取消但底层枚举仍阻塞，重复调用也不能开启新的系统调用。
	rt.RunDiscovery(context.Background())
	close(release)
	waitDiscoveryDone(t, returned)
	if scans.Load() != 1 {
		t.Fatal("repeated RunDiscovery overlapped enumeration")
	}
}

func TestDiscoveryConfigSnapshotsAndGlobalChangesRejected(t *testing.T) {
	rt, cfg := discoveryTestRuntime(t)
	cfg.SerialDiscovery.Exclude = []string{"COM1"}
	isolated := NewRuntime(cfg, rt.pm, rt.tm)
	cfg.SerialDiscovery.Exclude[0] = "COM2"
	copy := isolated.Config()
	copy.SerialDiscovery.Exclude[0] = "COM3"
	if isolated.Config().SerialDiscovery.Exclude[0] != "COM1" {
		t.Fatal("runtime discovery configuration exposes mutable aliases")
	}
	for _, field := range []string{"enabled", "interval", "exclude"} {
		candidate := rt.Config()
		switch field {
		case "enabled":
			candidate.SerialDiscovery.Enabled = false
		case "interval":
			candidate.SerialDiscovery.ScanInterval = time.Second
		case "exclude":
			candidate.SerialDiscovery.Exclude = []string{"COM1"}
		}
		if _, err := rt.ApplyConfig(candidate); err == nil {
			t.Fatalf("PUT accepted global discovery change: %s", field)
		}
	}
	if !rt.Config().SerialDiscovery.Enabled || len(rt.Config().Ports) != 0 {
		t.Fatal("rejected discovery changes modified runtime")
	}
}
