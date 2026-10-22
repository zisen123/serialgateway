package tunnel

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
)

type fakeManagedTunnel struct {
	starts        int
	stops         atomic.Int32
	forwards      []ForwardSpec
	stopEntered   chan struct{}
	stopRelease   <-chan struct{}
	forwardMu     sync.Mutex
	removeEntered chan struct{}
	removeRelease <-chan struct{}
	removed       []int
}

func (f *fakeManagedTunnel) RemoveForward(port int) error {
	f.forwardMu.Lock()
	defer f.forwardMu.Unlock()
	f.removed = append(f.removed, port)
	if f.removeEntered != nil {
		close(f.removeEntered)
	}
	if f.removeRelease != nil {
		<-f.removeRelease
	}
	retained := make([]ForwardSpec, 0, len(f.forwards))
	for _, forward := range f.forwards {
		if forward.RemotePort != port {
			retained = append(retained, forward)
		}
	}
	f.forwards = retained
	return nil
}

func (f *fakeManagedTunnel) Start() { f.starts++ }
func (f *fakeManagedTunnel) Stop() {
	f.stops.Add(1)
	if f.stopEntered != nil {
		close(f.stopEntered)
	}
	if f.stopRelease != nil {
		<-f.stopRelease
	}
}

func fakeManager() (*Manager, *[]*fakeManagedTunnel) {
	m := NewManager(slog.Default())
	children := []*fakeManagedTunnel{}
	m.factory = func(_ tunnelSpec, forwards []ForwardSpec) (Tunnel, error) {
		child := &fakeManagedTunnel{forwards: append([]ForwardSpec(nil), forwards...)}
		children = append(children, child)
		return child, nil
	}
	return m, &children
}

func testTunnel(name string, remotePort int) config.ReverseTunnelConfig {
	return config.ReverseTunnelConfig{Name: name, Host: "relay.example", User: "test", Password: "relay-secret", RemotePort: remotePort, LocalPort: 8080}
}

func mustPrepareCommit(t *testing.T, m *Manager, cfg *config.Config) []string {
	t.Helper()
	plan, err := m.Prepare(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return m.Commit(plan)
}

func TestManagerPrepareCommitIdempotent(t *testing.T) {
	m, children := fakeManager()
	cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("api", 18080)}}
	plan, err := m.Prepare(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Snapshot()) != 0 || len(*children) != 1 || (*children)[0].starts != 0 {
		t.Fatal("Prepare started or registered a tunnel")
	}
	// 应用默认值和移交计划不得修改调用者的配置。
	if cfg.ReverseTunnels[0].Port != 0 || cfg.ReverseTunnels[0].Kind != "" {
		t.Fatal("Prepare modified input")
	}
	if got := m.Commit(plan); !reflect.DeepEqual(got, []string{"api"}) {
		t.Fatalf("Commit=%v", got)
	}
	if (*children)[0].starts != 1 {
		t.Fatal("child not started exactly once")
	}
	if got := m.Commit(plan); len(got) != 0 {
		t.Fatal("plan committed twice")
	}
	cfg.ReverseTunnels[0].Kind = "tcp"
	cfg.ReverseTunnels[0].Mode = "tcp"
	cfg.ReverseTunnels[0].TargetPassword = "ignored-target-secret"
	if got := mustPrepareCommit(t, m, cfg); len(got) != 0 || len(*children) != 1 {
		t.Fatalf("same config not idempotent: %v", got)
	}
	snapshot := m.Snapshot()
	if len(snapshot) != 1 || snapshot[0].State != "accepted" {
		t.Fatalf("Snapshot=%+v", snapshot)
	}
	snapshot[0].Forwards[0].RemotePort = 999
	if m.Snapshot()[0].Forwards[0].RemotePort != 18080 {
		t.Fatal("Snapshot shares mutable storage")
	}
	serialized, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"relay-secret", "ignored-target-secret", "password", "private_key", "user"} {
		if strings.Contains(string(serialized), secret) {
			t.Fatalf("Snapshot leaks %q", secret)
		}
	}
	cfg.ReverseTunnels[0].RemotePort++
	if _, err := m.Prepare(cfg); err == nil {
		t.Fatal("same name different config accepted")
	}
	m.Stop()
	m.Stop()
	if (*children)[0].stops.Load() != 1 || m.Snapshot()[0].State != "stopped" {
		t.Fatal("Stop did not stop child")
	}
	if _, err := m.Prepare(cfg); err == nil {
		t.Fatal("Prepare after Stop accepted")
	}
}

func TestManagerSerialDeltaKeepsChildren(t *testing.T) {
	m, children := fakeManager()
	cfg := &config.Config{SerialSSHTunnel: testTunnel("ignored-legacy-name", 10000)}
	if got := mustPrepareCommit(t, m, cfg); !reflect.DeepEqual(got, []string{"serial_ssh_tunnel"}) {
		t.Fatalf("empty serial registration=%v", got)
	}
	if len(*children) != 0 || len(m.Snapshot()[0].Forwards) != 0 {
		t.Fatal("empty logical serial opened a connection")
	}
	cfg.Ports = []config.PortConfig{{Device: "COM3"}}
	if got := mustPrepareCommit(t, m, cfg); !reflect.DeepEqual(got, []string{"serial_ssh_tunnel"}) {
		t.Fatalf("first delta=%v", got)
	}
	cfg.Ports = append(cfg.Ports, config.PortConfig{Device: "COM25"})
	// 旧串口隧道忽略的字段不能触发重配置或重连。
	cfg.SerialSSHTunnel.RemotePort = -1
	cfg.SerialSSHTunnel.LocalPort = 999999
	cfg.SerialSSHTunnel.Mode = "ignored"
	cfg.SerialSSHTunnel.TargetPrivateKey = "/missing/ignored/key"
	if got := mustPrepareCommit(t, m, cfg); !reflect.DeepEqual(got, []string{"serial_ssh_tunnel"}) {
		t.Fatalf("second delta=%v", got)
	}
	if len(*children) != 2 {
		t.Fatalf("children=%d", len(*children))
	}
	if !reflect.DeepEqual((*children)[0].forwards, []ForwardSpec{{Label: "COM3", RemotePort: 2203, TargetHost: "127.0.0.1", TargetPort: 2203}}) {
		t.Fatal("first child mapping changed")
	}
	if !reflect.DeepEqual((*children)[1].forwards, []ForwardSpec{{Label: "COM25", RemotePort: 2225, TargetHost: "127.0.0.1", TargetPort: 2225}}) {
		t.Fatal("delta child contains old forwards")
	}
	for _, child := range *children {
		if child.starts != 1 || child.stops.Load() != 0 {
			t.Fatal("old child restarted or stopped")
		}
	}
	if len(m.Snapshot()[0].Forwards) != 2 {
		t.Fatal("logical forwards missing")
	}
	// 遗漏不是删除：保留的旧转发仍占用其端口。
	cfg.Ports = nil
	if got := mustPrepareCommit(t, m, cfg); len(got) != 0 {
		t.Fatalf("omission changed tunnel: %v", got)
	}
	cfg.ReverseTunnels = []config.ReverseTunnelConfig{testTunnel("conflict", 2203)}
	if _, err := m.Prepare(cfg); err == nil {
		t.Fatal("omitted old serial forward lost reservation")
	}
	cfg.ReverseTunnels = nil
	cfg.SSH.BasePort = 2300
	if _, err := m.Prepare(cfg); err == nil {
		t.Fatal("same serial name changed base port accepted")
	}
	m.Stop()
	for _, child := range *children {
		if child.stops.Load() != 1 {
			t.Fatal("delta child not stopped")
		}
	}
}

func TestManagerLegacyAndPositionalNames(t *testing.T) {
	m, children := fakeManager()
	cfg := &config.Config{
		ReverseTunnel:    testTunnel("ignored", 18080),
		AdbReverseTunnel: testTunnel("ignored", 15037),
		ReverseTunnels:   []config.ReverseTunnelConfig{testTunnel("", 18081)},
	}
	got := mustPrepareCommit(t, m, cfg)
	want := []string{"reverse_tunnel", "adb_reverse_tunnel", "reverse_tunnels[0]"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("names=%v", got)
	}
	if got := mustPrepareCommit(t, m, cfg); len(got) != 0 || len(*children) != 3 {
		t.Fatal("positional tunnel was not reused")
	}
}

func TestManagerValidationDoesNotStart(t *testing.T) {
	cases := map[string]func(*config.Config){
		"kind": func(c *config.Config) { c.ReverseTunnels[1].Kind = "unknown" },
		"mode": func(c *config.Config) { c.ReverseTunnels[1].Mode = "unknown" },
		"local proxy": func(c *config.Config) {
			c.ReverseTunnels[1].Kind = "local_forward"
			c.ReverseTunnels[1].Mode = "ssh_proxy"
		},
		"remote port":    func(c *config.Config) { c.ReverseTunnels[1].RemotePort = 65536 },
		"local port":     func(c *config.Config) { c.ReverseTunnels[1].LocalPort = -1 },
		"ssh port":       func(c *config.Config) { c.ReverseTunnels[1].Port = -1 },
		"key":            func(c *config.Config) { c.ReverseTunnels[1].PrivateKeyFile = "/nonexistent/key" },
		"auth":           func(c *config.Config) { c.ReverseTunnels[1].Password = "" },
		"host":           func(c *config.Config) { c.ReverseTunnels[1].Host = "relay.example:22" },
		"bind":           func(c *config.Config) { c.ReverseTunnels[1].BindAddress = "bad bind" },
		"target":         func(c *config.Config) { c.ReverseTunnels[1].TargetHost = "bad target" },
		"duplicate name": func(c *config.Config) { c.ReverseTunnels[1].Name = "first" },
		"reserved name":  func(c *config.Config) { c.ReverseTunnels[1].Name = "serial_ssh_tunnel" },
		"proxy no target user": func(c *config.Config) {
			c.ReverseTunnels[1].Mode = "ssh_proxy"
			c.ReverseTunnels[1].TargetPassword = "secret"
		},
		"proxy target key": func(c *config.Config) {
			c.ReverseTunnels[1].Mode = "ssh_proxy"
			c.ReverseTunnels[1].TargetUser = "root"
			c.ReverseTunnels[1].TargetPrivateKey = "/nonexistent/key"
		},
		"proxy inbound auth": func(c *config.Config) {
			c.ReverseTunnels[1].Mode = "ssh_proxy"
			c.ReverseTunnels[1].TargetUser = "root"
			c.ReverseTunnels[1].TargetPassword = "secret"
			c.SSH.Auth.Type = "publickey"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m, children := fakeManager()
			cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("first", 18080), testTunnel("second", 18081)}}
			mutate(cfg)
			if _, err := m.Prepare(cfg); err == nil {
				t.Fatal("invalid config accepted")
			}
			if len(*children) != 0 || len(m.Snapshot()) != 0 {
				t.Fatal("validation failure created/started/registered children")
			}
		})
	}
}

func TestManagerConflictPreflight(t *testing.T) {
	cases := map[string]func(*config.Config){
		"remote ignores bind": func(c *config.Config) {
			c.ReverseTunnels[1].RemotePort = 18080
			c.ReverseTunnels[0].BindAddress = "127.0.0.1"
			c.ReverseTunnels[1].BindAddress = "0.0.0.0"
		},
		"remote host canonical": func(c *config.Config) {
			c.ReverseTunnels[1].RemotePort = 18080
			c.ReverseTunnels[1].Host = "RELAY.EXAMPLE."
		},
		"local wildcard": func(c *config.Config) {
			c.ReverseTunnels[0].Kind = "local_forward"
			c.ReverseTunnels[0].LocalPort = 19825
			c.ReverseTunnels[0].BindAddress = "0.0.0.0"
			c.ReverseTunnels[1].Kind = "local_forward"
			c.ReverseTunnels[1].LocalPort = 19825
			c.ReverseTunnels[1].BindAddress = "127.0.0.1"
		},
		"local ipv6 wildcard": func(c *config.Config) {
			c.ReverseTunnels[0].Kind = "local_forward"
			c.ReverseTunnels[0].LocalPort = 19825
			c.ReverseTunnels[0].BindAddress = "::"
			c.ReverseTunnels[1].Kind = "local_forward"
			c.ReverseTunnels[1].LocalPort = 19825
			c.ReverseTunnels[1].BindAddress = "127.0.0.1"
		},
		"local serial": func(c *config.Config) {
			c.Ports = []config.PortConfig{{Device: "COM3"}}
			c.ReverseTunnels[1].Kind = "local_forward"
			c.ReverseTunnels[1].LocalPort = 2203
		},
		"local HTTP": func(c *config.Config) {
			c.ReverseTunnels[1].Kind = "local_forward"
			c.ReverseTunnels[1].LocalPort = 8080
		},
		"serial duplicate": func(c *config.Config) { c.Ports = []config.PortConfig{{Device: "COM3"}, {Device: "COM03"}} },
		"serial range":     func(c *config.Config) { c.Ports = []config.PortConfig{{Device: "COM65535"}} },
		"serial unknown":   func(c *config.Config) { c.Ports = []config.PortConfig{{Device: "unknown"}} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m, children := fakeManager()
			cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("first", 18080), testTunnel("second", 18081)}}
			mutate(cfg)
			if _, err := m.Prepare(cfg); err == nil {
				t.Fatal("conflict accepted")
			}
			if len(*children) != 0 {
				t.Fatal("preflight constructed a child")
			}
		})
	}
}

func TestManagerExistingConflictsAndSeparateEndpoints(t *testing.T) {
	m, children := fakeManager()
	cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("first", 18080)}}
	mustPrepareCommit(t, m, cfg)
	cfg.ReverseTunnels = []config.ReverseTunnelConfig{testTunnel("second", 18080)}
	if _, err := m.Prepare(cfg); err == nil {
		t.Fatal("omitted existing listener conflict accepted")
	}
	cfg.ReverseTunnels[0].Port = 2222
	mustPrepareCommit(t, m, cfg)
	if len(*children) != 2 {
		t.Fatal("separate SSH endpoint wrongly conflicts")
	}
}

func TestManagerFactoryFailureNeverStarts(t *testing.T) {
	m, children := fakeManager()
	factory := m.factory
	m.factory = func(spec tunnelSpec, forwards []ForwardSpec) (Tunnel, error) {
		if spec.cfg.Name == "second" {
			return nil, errors.New("fake construction failure")
		}
		return factory(spec, forwards)
	}
	cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("first", 18080), testTunnel("second", 18081)}}
	if _, err := m.Prepare(cfg); err == nil {
		t.Fatal("construction failure accepted")
	}
	if len(*children) != 1 || (*children)[0].starts != 0 || len(m.Snapshot()) != 0 {
		t.Fatal("failed plan started a child")
	}
}

func TestManagerPrivateKeyParsing(t *testing.T) {
	m, children := fakeManager()
	keyPath := filepath.Join(t.TempDir(), "invalid_key")
	if err := os.WriteFile(keyPath, []byte("secret-not-a-key"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("bad-key", 18080)}}
	cfg.ReverseTunnels[0].PrivateKeyFile = keyPath
	_, err := m.Prepare(cfg)
	if err == nil || strings.Contains(err.Error(), "secret-not-a-key") || strings.Contains(err.Error(), keyPath) {
		t.Fatalf("invalid key error=%v", err)
	}
	if len(*children) != 0 {
		t.Fatal("bad key constructed a child")
	}
}

func TestManagerNewReverseDisablesCleanup(t *testing.T) {
	m := NewManager(nil)
	cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("safe", 18080)}}
	plan, err := m.Prepare(cfg)
	if err != nil {
		t.Fatal(err)
	}
	child, ok := plan.additions[0].child.(*ReverseTunnel)
	if !ok || !child.disableRemoteCleanup {
		t.Fatal("Manager child can kill remote port holders")
	}
	legacy := New(&cfg.ReverseTunnels[0], &cfg.SSH, slog.Default())
	if legacy.disableRemoteCleanup {
		t.Fatal("direct New lost legacy cleanup")
	}
}

func TestManagerSnapshotStopConcurrent(t *testing.T) {
	m := NewManager(nil)
	cfg := &config.Config{SerialSSHTunnel: testTunnel("", 10000)}
	mustPrepareCommit(t, m, cfg) // Logical only, no network or fake data races.
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				m.Snapshot()
			}
		}()
	}
	m.Stop()
	wg.Wait()
}

func TestManagerRemoveSerialStopsAllDeltasOnly(t *testing.T) {
	m, children := fakeManager()
	t.Cleanup(m.Stop)
	cfg := &config.Config{
		SerialSSHTunnel: testTunnel("", 10000),
		ReverseTunnels:  []config.ReverseTunnelConfig{testTunnel("other", 18080)},
	}
	mustPrepareCommit(t, m, cfg)
	other := (*children)[0]
	for _, device := range []string{"COM3", "COM25", "COM7"} {
		cfg.Ports = append(cfg.Ports, config.PortConfig{Device: device})
		mustPrepareCommit(t, m, cfg)
	}
	if len(*children) != 4 {
		t.Fatalf("children=%d", len(*children))
	}
	if err := m.Remove("serial_ssh_tunnel"); err != nil {
		t.Fatal(err)
	}
	for _, child := range (*children)[1:] {
		if child.starts != 1 || child.stops.Load() != 1 {
			t.Fatal("serial delta child was not stopped exactly once")
		}
	}
	if other.stops.Load() != 0 {
		t.Fatal("unrelated tunnel was stopped")
	}
	if snapshot := m.Snapshot(); len(snapshot) != 1 || snapshot[0].Name != "other" || snapshot[0].State != "accepted" {
		t.Fatalf("Snapshot=%+v", snapshot)
	}
	if err := m.Remove("serial_ssh_tunnel"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repeated Remove=%v", err)
	}

	// 全部 delta 的端口已释放，可供其他逻辑隧道复用。
	reuse := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{
		testTunnel("reuse3", 2203), testTunnel("reuse25", 2225), testTunnel("reuse7", 2207),
	}}
	mustPrepareCommit(t, m, reuse)
	for _, name := range []string{"reuse3", "reuse25", "reuse7"} {
		if err := m.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
	if got := mustPrepareCommit(t, m, cfg); !reflect.DeepEqual(got, []string{"serial_ssh_tunnel"}) {
		t.Fatalf("readd=%v", got)
	}
	readded := (*children)[len(*children)-1]
	if len(readded.forwards) != 3 || readded.stops.Load() != 0 || other.stops.Load() != 0 {
		t.Fatal("readd changed existing tunnel or missed serial forwards")
	}
	m.Stop()
	for _, child := range *children {
		if child.stops.Load() != 1 {
			t.Fatal("Remove and Stop did not share one cleanup")
		}
	}
}

func TestManagerRemoveReleasesNameAndListener(t *testing.T) {
	for _, kind := range []string{"tcp", "local_forward"} {
		t.Run(kind, func(t *testing.T) {
			m, children := fakeManager()
			t.Cleanup(m.Stop)
			original := testTunnel("original", 18080)
			original.Kind, original.LocalPort = kind, 19825
			cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{original}}
			mustPrepareCommit(t, m, cfg)
			replacement := original
			replacement.Name = "replacement"
			cfg.ReverseTunnels[0] = replacement
			if _, err := m.Prepare(cfg); err == nil {
				t.Fatal("occupied listener accepted")
			}
			if err := m.Remove(original.Name); err != nil {
				t.Fatal(err)
			}
			if (*children)[0].stops.Load() != 1 || len(m.Snapshot()) != 0 {
				t.Fatal("Remove did not stop and unregister tunnel")
			}
			mustPrepareCommit(t, m, cfg)
			if err := m.Remove(replacement.Name); err != nil {
				t.Fatal(err)
			}
			// 原名称也可以携带不同配置重添，而不是误判为修改旧项。
			original.Password = "replacement-secret"
			cfg.ReverseTunnels[0] = original
			if got := mustPrepareCommit(t, m, cfg); !reflect.DeepEqual(got, []string{"original"}) {
				t.Fatalf("readd=%v", got)
			}
		})
	}
}

func TestManagerRemoveMissingHasNoEffects(t *testing.T) {
	m, children := fakeManager()
	t.Cleanup(m.Stop)
	cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("existing", 18080)}}
	mustPrepareCommit(t, m, cfg)
	before := m.Snapshot()
	cfg.ReverseTunnels = []config.ReverseTunnelConfig{testTunnel("planned", 18081)}
	plan, err := m.Prepare(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"missing", ""} {
		if err := m.Remove(name); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Remove(%q)=%v", name, err)
		}
	}
	if !reflect.DeepEqual(m.Snapshot(), before) || (*children)[0].stops.Load() != 0 {
		t.Fatal("missing Remove changed another entry")
	}
	if got := m.Commit(plan); !reflect.DeepEqual(got, []string{"planned"}) {
		t.Fatalf("missing Remove invalidated plan: %v", got)
	}
}

func TestManagerRemoveInvalidatesPreparedPlans(t *testing.T) {
	for _, kind := range []string{"tcp", "serial_ssh"} {
		t.Run(kind, func(t *testing.T) {
			m, children := fakeManager()
			t.Cleanup(m.Stop)
			entry := testTunnel("removed", 18080)
			entry.Kind = kind
			cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{entry}, Ports: []config.PortConfig{{Device: "COM3"}}}
			mustPrepareCommit(t, m, cfg)
			cfg.Ports = append(cfg.Ports, config.PortConfig{Device: "COM25"})
			cfg.ReverseTunnels = append(cfg.ReverseTunnels, testTunnel("stale", 18081))
			plan, err := m.Prepare(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Remove("removed"); err != nil {
				t.Fatal(err)
			}
			if got := m.Commit(plan); len(got) != 0 || len(m.Snapshot()) != 0 {
				t.Fatalf("stale plan resurrected removed entry: %v", got)
			}
			for _, child := range (*children)[1:] {
				if child.starts != 0 || child.stops.Load() != 0 {
					t.Fatal("stale prepared child was started or stopped")
				}
			}
			// 重添同名不能使删除前的计划再次有效。
			mustPrepareCommit(t, m, &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{entry}})
			if got := m.Commit(plan); len(got) != 0 {
				t.Fatalf("stale plan accepted after readd: %v", got)
			}
		})
	}
}

func TestManagerRemoveEmptySerialTunnel(t *testing.T) {
	m, children := fakeManager()
	t.Cleanup(m.Stop)
	cfg := &config.Config{SerialSSHTunnel: testTunnel("", 10000)}
	mustPrepareCommit(t, m, cfg)
	if err := m.Remove("serial_ssh_tunnel"); err != nil {
		t.Fatal(err)
	}
	if len(*children) != 0 || len(m.Snapshot()) != 0 {
		t.Fatal("empty logical tunnel created a child or remained registered")
	}
	mustPrepareCommit(t, m, cfg)
}

func waitManagerSignal(t *testing.T, ch <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func waitManagerRemove(t *testing.T, ch <-chan error) {
	t.Helper()
	select {
	case err := <-ch:
		if err != nil {
			t.Fatalf("Remove=%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Remove")
	}
}

func managerSnapshotWithoutBlocking(t *testing.T, m *Manager) []Status {
	t.Helper()
	snapshots := make(chan []Status, 1)
	go func() { snapshots <- m.Snapshot() }()
	select {
	case snapshot := <-snapshots:
		return snapshot
	case <-time.After(3 * time.Second):
		t.Fatal("Snapshot blocked while a child was stopping")
		return nil
	}
}

func TestManagerRemoveKeepsReservationsUntilAllChildrenStop(t *testing.T) {
	m, children := fakeManager()
	t.Cleanup(m.Stop)
	cfg := &config.Config{SerialSSHTunnel: testTunnel("", 10000), Ports: []config.PortConfig{{Device: "COM3"}}}
	mustPrepareCommit(t, m, cfg)
	cfg.Ports = append(cfg.Ports, config.PortConfig{Device: "COM25"})
	mustPrepareCommit(t, m, cfg)
	releases := []chan struct{}{make(chan struct{}), make(chan struct{})}
	var releaseOnce [2]sync.Once
	for i, child := range *children {
		child.stopEntered = make(chan struct{})
		child.stopRelease = releases[i]
		t.Cleanup(func() { releaseOnce[i].Do(func() { close(releases[i]) }) })
	}
	removed := make(chan error, 1)
	go func() { removed <- m.Remove("serial_ssh_tunnel") }()
	for _, child := range *children {
		// 两个 Stop 都应先收到停止信号，不因另一个子隧道阻塞而迟迟未开始。
		waitManagerSignal(t, child.stopEntered, "serial delta Stop")
	}
	if snapshot := managerSnapshotWithoutBlocking(t, m); len(snapshot) != 1 || snapshot[0].State != "deleting" || len(snapshot[0].Forwards) != 2 {
		t.Fatalf("Snapshot=%+v", snapshot)
	}
	if _, err := m.Prepare(cfg); err == nil {
		t.Fatal("deleting name accepted")
	}
	if err := m.Remove("serial_ssh_tunnel"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("concurrent repeated Remove=%v", err)
	}
	reuse := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("reuse", 2203)}}
	if _, err := m.Prepare(reuse); err == nil {
		t.Fatal("listener released before Stop completed")
	}
	other := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("other", 18080)}}
	mustPrepareCommit(t, m, other)
	otherChild := (*children)[2]
	pendingCfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("during-delete", 18081)}}
	pending, err := m.Prepare(pendingCfg)
	if err != nil {
		t.Fatal(err)
	}
	releaseOnce[0].Do(func() { close(releases[0]) })
	select {
	case err := <-removed:
		t.Fatalf("Remove finished before all deltas stopped: %v", err)
	default:
	}
	reuse.ReverseTunnels[0].RemotePort = 2225
	if _, err := m.Prepare(reuse); err == nil {
		t.Fatal("remaining delta lost its reservation")
	}
	releaseOnce[1].Do(func() { close(releases[1]) })
	waitManagerRemove(t, removed)
	if got := m.Commit(pending); len(got) != 0 {
		t.Fatalf("plan prepared during deletion was not invalidated: %v", got)
	}
	if otherChild.starts != 1 || otherChild.stops.Load() != 0 {
		t.Fatal("deletion changed unrelated tunnel")
	}
	mustPrepareCommit(t, m, reuse)
	if snapshot := m.Snapshot(); len(snapshot) != 2 || snapshot[0].Name != "other" || snapshot[1].Name != "reuse" {
		t.Fatalf("Snapshot=%+v", snapshot)
	}
}

func TestManagerRemoveAndStopShareCleanup(t *testing.T) {
	m, children := fakeManager()
	t.Cleanup(m.Stop)
	cfg := &config.Config{
		SerialSSHTunnel: testTunnel("", 10000),
		Ports:           []config.PortConfig{{Device: "COM3"}},
		ReverseTunnels:  []config.ReverseTunnelConfig{testTunnel("other", 18080)},
	}
	mustPrepareCommit(t, m, cfg)
	cfg.Ports = append(cfg.Ports, config.PortConfig{Device: "COM25"})
	mustPrepareCommit(t, m, cfg)
	other := (*children)[1]
	other.stopEntered = make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	for _, child := range []*fakeManagedTunnel{(*children)[0], (*children)[2]} {
		child.stopEntered = make(chan struct{})
		child.stopRelease = release
	}
	removed := make(chan error, 1)
	go func() { removed <- m.Remove("serial_ssh_tunnel") }()
	waitManagerSignal(t, (*children)[0].stopEntered, "first serial Stop")
	waitManagerSignal(t, (*children)[2].stopEntered, "second serial Stop")
	stopped := make(chan struct{})
	go func() { m.Stop(); close(stopped) }()
	waitManagerSignal(t, other.stopEntered, "unrelated Stop")
	repeatedStop := make(chan struct{})
	go func() { m.Stop(); close(repeatedStop) }()
	for _, name := range []string{"serial_ssh_tunnel", "other", "missing"} {
		if err := m.Remove(name); !errors.Is(err, ErrStopped) {
			t.Fatalf("Remove after Stop(%q)=%v", name, err)
		}
	}
	if _, err := m.Prepare(cfg); !errors.Is(err, ErrStopped) {
		t.Fatalf("Prepare after Stop=%v", err)
	}
	if snapshot := managerSnapshotWithoutBlocking(t, m); len(snapshot) != 2 || snapshot[0].State != "stopped" || snapshot[1].State != "stopped" {
		t.Fatalf("Snapshot=%+v", snapshot)
	}
	for _, done := range []<-chan struct{}{stopped, repeatedStop} {
		select {
		case <-done:
			t.Fatal("Stop returned before deleting children stopped")
		default:
		}
	}
	releaseOnce.Do(func() { close(release) })
	waitManagerRemove(t, removed)
	waitManagerSignal(t, stopped, "Stop completion")
	waitManagerSignal(t, repeatedStop, "repeated Stop completion")
	for _, child := range *children {
		if child.stops.Load() != 1 {
			t.Fatalf("child Stop calls=%d", child.stops.Load())
		}
	}
	if snapshot := m.Snapshot(); len(snapshot) != 1 || snapshot[0].Name != "other" || snapshot[0].State != "stopped" {
		t.Fatalf("Snapshot=%+v", snapshot)
	}
}

func TestManagerStopRejectsRemoveWithoutLosingCleanup(t *testing.T) {
	m, children := fakeManager()
	t.Cleanup(m.Stop)
	cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("retained", 18080)}}
	mustPrepareCommit(t, m, cfg)
	child := (*children)[0]
	plan, err := m.Prepare(&config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("pending", 18081)}})
	if err != nil {
		t.Fatal(err)
	}
	pendingChild := (*children)[1]
	child.stopEntered = make(chan struct{})
	release := make(chan struct{})
	child.stopRelease = release
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	stopped := make(chan struct{})
	go func() { m.Stop(); close(stopped) }()
	waitManagerSignal(t, child.stopEntered, "Stop")
	if got := m.Commit(plan); len(got) != 0 || pendingChild.starts != 0 || pendingChild.stops.Load() != 0 {
		t.Fatalf("Commit during Stop started prepared child: %v", got)
	}
	if err := m.Remove("retained"); !errors.Is(err, ErrStopped) {
		t.Fatalf("Remove during Stop=%v", err)
	}
	if snapshot := managerSnapshotWithoutBlocking(t, m); len(snapshot) != 1 || snapshot[0].Name != "retained" || snapshot[0].State != "stopped" {
		t.Fatalf("Snapshot=%+v", snapshot)
	}
	releaseOnce.Do(func() { close(release) })
	waitManagerSignal(t, stopped, "Stop completion")
	if err := m.Remove("retained"); !errors.Is(err, ErrStopped) {
		t.Fatalf("Remove after Stop=%v", err)
	}
	if child.stops.Load() != 1 || len(m.Snapshot()) != 1 {
		t.Fatal("Remove after Stop lost cleanup or deleted entry")
	}
}

func TestManagerRemoveSerialPortKeepsSharedChildrenAndLogicalConfigs(t *testing.T) {
	m, children := fakeManager()
	t.Cleanup(m.Stop)
	serial := testTunnel("extra-serial", 1)
	serial.Kind, serial.Host = "serial_ssh", "other-relay.example"
	ordinary := testTunnel("ordinary", 2203)
	ordinary.Host = "tcp-relay.example"
	local := testTunnel("local", 18080)
	local.Kind, local.LocalPort = "local_forward", 19825
	proxy := testTunnel("proxy", 18081)
	proxy.Mode, proxy.TargetUser = "ssh_proxy", "root"
	cfg := &config.Config{
		SerialSSHTunnel: testTunnel("", 1),
		ReverseTunnels:  []config.ReverseTunnelConfig{serial, ordinary, local, proxy},
		Ports:           []config.PortConfig{{Device: "COM3"}, {Device: "COM25"}},
	}
	mustPrepareCommit(t, m, cfg)
	shared := []*fakeManagedTunnel{(*children)[0], (*children)[1]}
	unrelated := append([]*fakeManagedTunnel(nil), (*children)[2:]...)
	cfg.Ports = append(cfg.Ports, config.PortConfig{Device: "COM7"})
	oldPlan, err := m.Prepare(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveSerialPort("COM3", 2203); err != nil {
		t.Fatal(err)
	}
	if got := m.Commit(oldPlan); len(got) != 0 {
		t.Fatalf("旧计划在删除后被接受: %v", got)
	}
	for _, child := range shared {
		if child.starts != 1 || child.stops.Load() != 0 || len(child.forwards) != 1 || child.forwards[0].Label != "COM25" || !reflect.DeepEqual(child.removed, []int{2203}) {
			t.Fatalf("共享 child 被重启或删除错误: %+v", child)
		}
	}
	for _, child := range unrelated {
		if child.stops.Load() != 0 || len(child.removed) != 0 {
			t.Fatal("串口删除影响了普通 TCP/local/ssh_proxy")
		}
	}
	cfg.Ports = []config.PortConfig{{Device: "COM25"}}
	count := len(*children)
	if got := mustPrepareCommit(t, m, cfg); len(got) != 0 || len(*children) != count {
		t.Fatal("删除后同配置重建了旧转发")
	}
	if err := m.RemoveSerialPort("COM3", 2203); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveSerialPort("COM25", 2225); err != nil {
		t.Fatal(err)
	}
	for _, child := range shared {
		if child.stops.Load() != 1 || len(child.forwards) != 0 {
			t.Fatal("空 child 没有停止")
		}
	}
	for _, status := range m.Snapshot() {
		if status.Kind == "serial_ssh" && (len(status.Forwards) != 0 || status.State != "accepted") {
			t.Fatalf("空逻辑隧道未保留: %+v", status)
		}
	}
	cfg.Ports = nil
	if got := mustPrepareCommit(t, m, cfg); len(got) != 0 {
		t.Fatal("空逻辑隧道同配置重新启动")
	}
	cfg.Ports = []config.PortConfig{{Device: "COM3"}}
	if got := mustPrepareCommit(t, m, cfg); len(got) != 2 {
		t.Fatalf("重新添加没有创建两个 delta: %v", got)
	}
	for _, child := range (*children)[len(*children)-2:] {
		if child.starts != 1 || len(child.forwards) != 1 || child.forwards[0].Label != "COM3" {
			t.Fatal("重新添加未只包含新增串口")
		}
	}
	m.Stop()
	for _, child := range shared {
		if child.stops.Load() != 1 {
			t.Fatal("空 child 被再次 Stop")
		}
	}
	if err := m.RemoveSerialPort("COM3", 2203); !errors.Is(err, ErrStopped) {
		t.Fatalf("停止后撤销=%v", err)
	}
}

func TestManagerRemoveSerialPortReservationsAndStopRace(t *testing.T) {
	m, children := fakeManager()
	t.Cleanup(m.Stop)
	cfg := &config.Config{SerialSSHTunnel: testTunnel("", 1), Ports: []config.PortConfig{{Device: "COM3"}, {Device: "COM25"}}}
	mustPrepareCommit(t, m, cfg)
	child := (*children)[0]
	child.removeEntered = make(chan struct{})
	release := make(chan struct{})
	child.removeRelease = release
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	removed := make(chan error, 1)
	go func() { removed <- m.RemoveSerialPort("COM3", 2203) }()
	waitManagerSignal(t, child.removeEntered, "RemoveForward")
	if snapshot := managerSnapshotWithoutBlocking(t, m); len(snapshot[0].Forwards) != 2 {
		t.Fatal("清理前提前释放预留")
	}
	if _, err := m.Prepare(cfg); err == nil {
		t.Fatal("删除期间接受同名计划")
	}
	reuse := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("reuse", 2203)}}
	if _, err := m.Prepare(reuse); err == nil {
		t.Fatal("删除期间复用了监听")
	}
	child.stopEntered = make(chan struct{})
	stopped := make(chan struct{})
	go func() { m.Stop(); close(stopped) }()
	waitManagerSignal(t, child.stopEntered, "Stop during RemoveForward")
	releaseOnce.Do(func() { close(release) })
	waitManagerRemove(t, removed)
	waitManagerSignal(t, stopped, "Stop")
	if child.stops.Load() != 1 || len(m.Snapshot()[0].Forwards) != 1 {
		t.Fatal("Stop/remove 竞态丢失清理或逻辑集合")
	}
}

func TestManagerConcurrentSerialPortRemovalPrepareSnapshotStop(t *testing.T) {
	m, children := fakeManager()
	cfg := &config.Config{SerialSSHTunnel: testTunnel("", 1), Ports: []config.PortConfig{{Device: "COM3"}, {Device: "COM25"}}}
	mustPrepareCommit(t, m, cfg)
	begin := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-begin
			for j := 0; j < 12; j++ {
				plan, err := m.Prepare(cfg)
				if err == nil {
					m.Commit(plan)
				}
				_ = m.RemoveSerialPort("COM3", 2203)
				m.Snapshot()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-begin
		m.Stop()
	}()
	close(begin)
	wg.Wait()
	m.Stop()
	for _, child := range *children {
		if child.starts > 1 || child.stops.Load() != int32(child.starts) {
			t.Fatalf("并发生命周期 starts=%d stops=%d", child.starts, child.stops.Load())
		}
	}
}

func TestManagerConcurrentPrepareCommitSnapshotRemoveStop(t *testing.T) {
	m, children := fakeManager()
	cfg := &config.Config{ReverseTunnels: []config.ReverseTunnelConfig{testTunnel("concurrent", 18080)}}
	mustPrepareCommit(t, m, cfg)
	var wg sync.WaitGroup
	begin := make(chan struct{})
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-begin
			for j := 0; j < 20; j++ {
				plan, err := m.Prepare(cfg)
				if err == nil {
					m.Commit(plan)
				}
				m.Snapshot()
				_ = m.Remove("concurrent")
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-begin
		for i := 0; i < 20; i++ {
			m.Snapshot()
		}
		m.Stop()
	}()
	close(begin)
	wg.Wait()
	m.Stop()
	for _, child := range *children {
		if child.starts > 1 || child.stops.Load() != int32(child.starts) {
			t.Fatalf("lifecycle starts=%d stops=%d", child.starts, child.stops.Load())
		}
	}
	if err := m.Remove("concurrent"); !errors.Is(err, ErrStopped) {
		t.Fatalf("Remove after concurrent Stop=%v", err)
	}
}
