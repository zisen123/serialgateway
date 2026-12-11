//go:build linux

package tunnel

// 这些测试直接在本机运行 reclaim_adb.py（与生产相同的 python3 -I -c 方式）。
// 被测“adb”是本测试二进制的硬链接/副本：init() 检测到环境变量后进入 helper 模式，
// 只在临时回环端口监听。全程不使用真实 adb、不使用 5037/15037，也不会触碰既有进程。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	gossh "golang.org/x/crypto/ssh"
)

const (
	reclaimHelperModeEnv = "SG_RECLAIM_ADB_TEST_HELPER"
	reclaimHelperPortEnv = "SG_RECLAIM_ADB_TEST_PORT"
)

func init() {
	mode := os.Getenv(reclaimHelperModeEnv)
	if mode == "" {
		return
	}
	reclaimHelperMain(mode)
	os.Exit(0)
}

// reclaimHelperMain 运行在“adb”副本里：listen/wildcard/ignoreterm/dupchild/child/sleep。
func reclaimHelperMain(mode string) {
	var ln net.Listener
	var err error
	port := os.Getenv(reclaimHelperPortEnv)
	switch mode {
	case "listen", "ignoreterm", "dupchild":
		ln, err = net.Listen("tcp4", "127.0.0.1:"+port)
	case "wildcard":
		ln, err = net.Listen("tcp4", "0.0.0.0:"+port)
	case "child", "sleep":
	default:
		os.Exit(90)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper listen:", err)
		os.Exit(91)
	}
	if mode == "ignoreterm" {
		signal.Ignore(syscall.SIGTERM)
	}
	if mode == "dupchild" {
		f, ferr := ln.(*net.TCPListener).File()
		if ferr != nil {
			os.Exit(92)
		}
		self, serr := os.Executable()
		if serr != nil {
			os.Exit(94)
		}
		child := exec.Command(self)
		child.Args = []string{"child-holder"}
		child.Env = []string{reclaimHelperModeEnv + "=child"}
		child.ExtraFiles = []*os.File{f}
		if cerr := child.Start(); cerr != nil {
			os.Exit(93)
		}
	}
	fmt.Println("ready")
	for {
		time.Sleep(time.Hour)
	}
}

// syncBuffer 让失败路径可以在子进程仍在运行时安全读取 stderr。
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type reclaimResult struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
	PID    *int   `json:"pid"`
}

type reclaimHelper struct {
	cmd  *exec.Cmd
	pid  int
	port int
	done chan struct{}
}

func (h *reclaimHelper) alive() bool {
	select {
	case <-h.done:
		return false
	default:
		return true
	}
}

func (h *reclaimHelper) waitExit(d time.Duration) bool {
	select {
	case <-h.done:
		return true
	case <-time.After(d):
		return false
	}
}

func reclaimTestScript(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("reclaim_adb.py")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func reclaimTestPython(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("reclaim script is Linux only")
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	return py
}

// 内核必须支持 pidfd_open，否则正例无意义。
func reclaimRequirePidfd(t *testing.T) {
	t.Helper()
	fd, _, errno := syscall.Syscall(434, uintptr(os.Getpid()), 0, 0)
	if errno != 0 {
		t.Skipf("kernel pidfd_open unavailable: %v", errno)
	}
	_ = syscall.Close(int(fd))
}

func reclaimFreePort(t *testing.T) int {
	t.Helper()
	for i := 0; i < 20; i++ {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		ln.Close()
		if port != 5037 && port != 15037 {
			return port
		}
	}
	t.Fatal("no usable ephemeral port")
	return 0
}

// reclaimExe 在临时目录下以指定文件名提供本测试二进制（优先硬链接，失败则复制）。
func reclaimExe(t *testing.T, name string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), name)
	if err := os.Link(self, dst); err == nil {
		return dst
	}
	in, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return dst
}

type helperSpec struct {
	exeName string   // 可执行文件名，默认 adb
	argv0   string   // argv[0]，默认 adb
	args    []string // argv[1:]，nil 表示精确的 fork-server 参数
	mode    string   // helper 模式，默认 listen
	port    int      // 监听端口，0 表示自动
}

func reclaimExactArgs(port int) []string {
	return []string{"-L", "tcp:" + strconv.Itoa(port), "fork-server", "server"}
}

func startReclaimHelper(t *testing.T, spec helperSpec) *reclaimHelper {
	t.Helper()
	if spec.exeName == "" {
		spec.exeName = "adb"
	}
	if spec.argv0 == "" {
		spec.argv0 = "adb"
	}
	if spec.mode == "" {
		spec.mode = "listen"
	}
	if spec.port == 0 {
		spec.port = reclaimFreePort(t)
	}
	if spec.args == nil {
		spec.args = reclaimExactArgs(spec.port)
	}
	exe := reclaimExe(t, spec.exeName)
	cmd := exec.Command(exe)
	cmd.Args = append([]string{spec.argv0}, spec.args...)
	cmd.Env = []string{
		reclaimHelperModeEnv + "=" + spec.mode,
		reclaimHelperPortEnv + "=" + strconv.Itoa(spec.port),
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, stdoutW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = stdoutW
	stderr := &syncBuffer{}
	cmd.Stderr = stderr
	err = cmd.Start()
	stdoutW.Close()
	if err != nil {
		stdout.Close()
		t.Fatal(err)
	}
	h := &reclaimHelper{cmd: cmd, pid: cmd.Process.Pid, port: spec.port, done: make(chan struct{})}
	ready := make(chan error, 1)
	go func() {
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "ready" {
			ready <- fmt.Errorf("helper not ready: %q %v", line, err)
			return
		}
		ready <- nil
		_, _ = io.Copy(io.Discard, stdout)
		stdout.Close()
	}()
	go func() {
		_ = cmd.Wait()
		close(h.done)
	}()
	t.Cleanup(func() {
		// 仅清理测试自己创建的进程组。
		_ = syscall.Kill(-h.pid, syscall.SIGKILL)
		<-h.done
	})
	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("%v (stderr=%q)", err, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("helper start timeout")
	}
	return h
}

// 包装器：在不改动被测脚本的前提下，对 os/signal 打桩并记录调用。
const reclaimWrapper = `
import os, sys, signal, json, time, select, socket, ctypes
cfg = json.loads(sys.argv[1])
logf = open(cfg["log"], "a")
def rec(**kw):
    logf.write(json.dumps(kw) + "\n")
    logf.flush()
def forbidden(*a, **k):
    rec(ev="kill")
    raise AssertionError("kill is forbidden")
os.kill = forbidden
os.killpg = forbidden
if "getuid" in cfg: os.getuid = lambda: cfg["getuid"]
if "geteuid" in cfg: os.geteuid = lambda: cfg["geteuid"]
if "getresuid" in cfg: os.getresuid = lambda: tuple(cfg["getresuid"])
if cfg.get("nopidfd"):
    if hasattr(os, "pidfd_open"): del os.pidfd_open
    if hasattr(signal, "pidfd_send_signal"): del signal.pidfd_send_signal
    def boom(*a, **k): raise OSError(38, "no pidfd")
    ctypes.CDLL = boom
if "arch" in cfg:
    if hasattr(os, "pidfd_open"): del os.pidfd_open
    if hasattr(signal, "pidfd_send_signal"): del signal.pidfd_send_signal
    if cfg.get("ptr32"):
        import struct
        calcsize = struct.calcsize
        struct.calcsize = lambda f: 4 if f == "P" else calcsize(f)
    class U(object): machine = cfg["arch"]
    os.uname = lambda: U()
    def cdll(*a, **k):
        rec(ev="cdll")
        raise OSError(38, "must not be reached")
    ctypes.CDLL = cdll
if cfg.get("slow"):
    os.pidfd_open = lambda pid, flags=0: time.sleep(10)
if cfg.get("ppid"):
    real = os.getppid
    calls = []
    def fake():
        calls.append(1)
        return real() if len(calls) == 1 else 1
    os.getppid = fake
if cfg.get("shim"):
    libc = ctypes.CDLL(None, use_errno=True)
    opened = []
    keep = []
    def sc(n, *a):
        r = libc.syscall(ctypes.c_long(n), *[ctypes.c_long(x) for x in a])
        if r < 0: raise OSError(ctypes.get_errno(), "sc")
        return r
    def p_open(pid, flags=0):
        fd = sc(434, pid, flags)
        opened.append(fd)
        rec(ev="open", pid=pid, fd=fd)
        return fd
    def p_send(fd, sig, siginfo=None, flags=0):
        rec(ev="send", fd=fd, sig=int(sig), known=(fd in opened))
        sc(424, fd, int(sig), 0, flags)
        if cfg.get("newholder"):
            p = select.poll(); p.register(fd, select.POLLIN); p.poll(3000)
            s = socket.socket()
            s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            s.bind(("127.0.0.1", cfg["port"])); s.listen(1); keep.append(s)
    os.pidfd_open = p_open
    signal.pidfd_send_signal = p_send
sys.argv = ["-c"] + cfg["args"]
exec(compile(open(cfg["script"]).read(), "reclaim_adb.py", "exec"), {"__name__": "__main__"})
`

type runOpts struct {
	hook map[string]any // nil 表示直接 python3 -I -c 脚本 参数
	args []string
}

type runOutput struct {
	result reclaimResult
	raw    string
	rc     int
	log    []map[string]any
	took   time.Duration
}

func runReclaim(t *testing.T, opts runOpts) runOutput {
	t.Helper()
	py := reclaimTestPython(t)
	script := reclaimTestScript(t)
	logPath := filepath.Join(t.TempDir(), "calls.log")
	var cmd *exec.Cmd
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if opts.hook == nil {
		src, err := os.ReadFile(script)
		if err != nil {
			t.Fatal(err)
		}
		cmd = exec.CommandContext(ctx, py, append([]string{"-I", "-c", string(src)}, opts.args...)...)
	} else {
		cfg := map[string]any{"script": script, "log": logPath, "args": opts.args}
		for k, v := range opts.hook {
			cfg[k] = v
		}
		data, _ := json.Marshal(cfg)
		cmd = exec.CommandContext(ctx, py, "-I", "-c", reclaimWrapper, string(data))
	}
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "SECRET_TEST_ENV=must-not-leak"}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	begin := time.Now()
	err := cmd.Run()
	out := runOutput{raw: stdout.String(), took: time.Since(begin)}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		out.rc = exitErr.ExitCode()
	default:
		t.Fatalf("run python: %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr must stay empty, got %q", stderr.String())
	}
	dec := json.NewDecoder(strings.NewReader(out.raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out.result); err != nil {
		t.Fatalf("bad JSON %q: %v", out.raw, err)
	}
	if !regexp.MustCompile(`^\{"state":"(reclaimed|refused)","reason":"[a-z_]{1,32}"(,"pid":[0-9]+)?\}\n$`).MatchString(out.raw) {
		t.Fatalf("output is not the fixed one-line shape: %q", out.raw)
	}
	if strings.Contains(out.raw, "must-not-leak") || strings.Contains(out.raw, os.TempDir()) {
		t.Fatalf("output leaks environment or paths: %q", out.raw)
	}
	switch out.result.State {
	case "reclaimed":
		if out.rc != 0 {
			t.Fatalf("reclaimed must exit 0, rc=%d", out.rc)
		}
	case "refused":
		if out.rc != 3 {
			t.Fatalf("refused must exit 3, rc=%d", out.rc)
		}
	}
	if raw, err := os.ReadFile(logPath); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if line == "" {
				continue
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Fatalf("bad call log line %q", line)
			}
			out.log = append(out.log, m)
		}
	}
	return out
}

func (o runOutput) events(kind string) []map[string]any {
	var res []map[string]any
	for _, m := range o.log {
		if m["ev"] == kind {
			res = append(res, m)
		}
	}
	return res
}

func requireRefused(t *testing.T, out runOutput, reason string) {
	t.Helper()
	if out.result.State != "refused" || out.result.Reason != reason {
		t.Fatalf("want refused/%s, got %q", reason, out.raw)
	}
}

func requireStillAlive(t *testing.T, h *reclaimHelper) {
	t.Helper()
	if h.waitExit(300 * time.Millisecond) {
		t.Fatalf("helper pid %d must not have been signalled", h.pid)
	}
}

func portStr(h *reclaimHelper) []string { return []string{strconv.Itoa(h.port)} }

func TestReclaimScriptShape(t *testing.T) {
	src, err := os.ReadFile(reclaimTestScript(t))
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.Valid(src) {
		t.Fatal("脚本必须是合法 UTF-8")
	}
	for _, b := range src {
		if b < 0x20 && b != '\n' {
			t.Fatalf("脚本不得含控制字符，发现 0x%02x", b)
		}
	}
	var code []byte
	for _, line := range bytes.Split(src, []byte("\n")) {
		if !bytes.HasPrefix(bytes.TrimSpace(line), []byte("#")) {
			code = append(append(code, line...), '\n')
		}
	}
	for _, banned := range []string{"SIGKILL", "sudo", "os.environ", "getenv", "subprocess", "os.system", "os.kill", "killpg"} {
		if bytes.Contains(code, []byte(banned)) {
			t.Fatalf("script must not use %q", banned)
		}
	}
	if bytes.Contains(src, []byte("kill -9")) {
		t.Fatal("script must not use kill -9")
	}
}

func TestReclaimScriptRejectsBadArguments(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		reason string
	}{
		{"none", nil, "bad_args"},
		{"two", []string{"2203", "2204"}, "bad_args"},
		{"empty", []string{""}, "bad_port"},
		{"zero", []string{"0"}, "bad_port"},
		{"too big", []string{"65536"}, "bad_port"},
		{"words", []string{"abc"}, "bad_port"},
		{"leading zero", []string{"02203"}, "bad_port"},
		{"sign", []string{"+2203"}, "bad_port"},
		{"negative", []string{"-1"}, "bad_port"},
		{"float", []string{"1e3"}, "bad_port"},
		{"space", []string{"2203 "}, "bad_port"},
		{"fullwidth digits", []string{"２２０３"}, "bad_port"},
		{"adb server port", []string{"5037"}, "reserved_port"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reclaimTestPython(t)
			out := runReclaim(t, runOpts{args: tc.args})
			requireRefused(t, out, tc.reason)
			if out.result.PID != nil {
				t.Fatalf("no pid expected: %q", out.raw)
			}
		})
	}
}

func TestReclaimScriptReclaimsExactAdbListener(t *testing.T) {
	reclaimRequirePidfd(t)
	cases := []struct {
		name  string
		argv0 string
		args  func(port int) []string
	}{
		{"plain", "adb", reclaimExactArgs},
		{"absolute argv0", "/opt/platform-tools/adb", reclaimExactArgs},
		{"reply fd", "adb", func(p int) []string { return append(reclaimExactArgs(p), "--reply-fd", "7") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reclaimTestPython(t)
			port := reclaimFreePort(t)
			target := startReclaimHelper(t, helperSpec{port: port, argv0: tc.argv0, args: tc.args(port)})
			// 同 UID 下另一个“adb”在别的端口，不能被波及。
			bystander := startReclaimHelper(t, helperSpec{})

			out := runReclaim(t, runOpts{args: portStr(target)})
			if out.result.State != "reclaimed" || out.result.Reason != "terminated" {
				t.Fatalf("want reclaimed, got %q", out.raw)
			}
			if out.result.PID == nil || *out.result.PID != target.pid {
				t.Fatalf("pid mismatch: %q want %d", out.raw, target.pid)
			}
			if !target.waitExit(2 * time.Second) {
				t.Fatal("target should have exited")
			}
			ws := target.cmd.ProcessState.Sys().(syscall.WaitStatus)
			if !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
				t.Fatalf("target must die from SIGTERM, status=%v", ws)
			}
			ln, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(port))
			if err != nil {
				t.Fatalf("port must be free after reclaim: %v", err)
			}
			ln.Close()
			requireStillAlive(t, bystander)
		})
	}
}

func TestReclaimScriptUsesOnePidfdForSigtermOnly(t *testing.T) {
	reclaimRequirePidfd(t)
	reclaimTestPython(t)
	target := startReclaimHelper(t, helperSpec{})
	out := runReclaim(t, runOpts{args: portStr(target), hook: map[string]any{"shim": true}})
	if out.result.State != "reclaimed" {
		t.Fatalf("want reclaimed, got %q", out.raw)
	}
	opens, sends := out.events("open"), out.events("send")
	if len(out.events("kill")) != 0 {
		t.Fatal("os.kill/killpg must never be used")
	}
	if len(opens) != 1 || int(opens[0]["pid"].(float64)) != target.pid {
		t.Fatalf("exactly one pidfd for the target expected: %v", opens)
	}
	if len(sends) != 1 || sends[0]["sig"].(float64) != float64(syscall.SIGTERM) ||
		sends[0]["fd"] != opens[0]["fd"] || sends[0]["known"] != true {
		t.Fatalf("exactly one SIGTERM through the same pidfd expected: %v", sends)
	}
}

func TestReclaimScriptRefusesWithoutListenerOrWithConflicts(t *testing.T) {
	reclaimRequirePidfd(t)
	t.Run("no listener", func(t *testing.T) {
		reclaimTestPython(t)
		out := runReclaim(t, runOpts{args: []string{strconv.Itoa(reclaimFreePort(t))}})
		requireRefused(t, out, "no_listener")
	})
	t.Run("wildcard listener", func(t *testing.T) {
		reclaimTestPython(t)
		h := startReclaimHelper(t, helperSpec{mode: "wildcard"})
		out := runReclaim(t, runOpts{args: portStr(h)})
		requireRefused(t, out, "conflicting_listener")
		requireStillAlive(t, h)
	})
	t.Run("ipv6 same port", func(t *testing.T) {
		reclaimTestPython(t)
		h := startReclaimHelper(t, helperSpec{})
		ln, err := net.Listen("tcp6", "[::1]:"+strconv.Itoa(h.port))
		if err != nil {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		defer ln.Close()
		out := runReclaim(t, runOpts{args: portStr(h)})
		requireRefused(t, out, "conflicting_listener")
		requireStillAlive(t, h)
	})
	t.Run("ipv6 wildcard same port", func(t *testing.T) {
		reclaimTestPython(t)
		h := startReclaimHelper(t, helperSpec{})
		ln, err := net.Listen("tcp6", "[::]:"+strconv.Itoa(h.port))
		if err != nil {
			t.Skipf("IPv6 unavailable: %v", err)
		}
		defer ln.Close()
		out := runReclaim(t, runOpts{args: portStr(h)})
		requireRefused(t, out, "conflicting_listener")
		requireStillAlive(t, h)
	})
	t.Run("socket shared with child", func(t *testing.T) {
		reclaimTestPython(t)
		h := startReclaimHelper(t, helperSpec{mode: "dupchild"})
		out := runReclaim(t, runOpts{args: portStr(h)})
		requireRefused(t, out, "owner_ambiguous")
		requireStillAlive(t, h)
	})
}

func TestReclaimScriptRefusesWrongProcessIdentity(t *testing.T) {
	reclaimRequirePidfd(t)
	port := func(p int) string { return "tcp:" + strconv.Itoa(p) }
	cases := []struct {
		name   string
		spec   func(p int) helperSpec
		reason string
	}{
		{"exe name differs", func(p int) helperSpec { return helperSpec{exeName: "notadb", port: p} }, "exe_mismatch"},
		{"exe name suffix", func(p int) helperSpec { return helperSpec{exeName: "adb2", port: p} }, "exe_mismatch"},
		{"argv0 differs", func(p int) helperSpec { return helperSpec{argv0: "adbd", port: p} }, "argv_mismatch"},
		{"argv0 is path to other name", func(p int) helperSpec { return helperSpec{argv0: "/usr/bin/adb.real", port: p} }, "argv_mismatch"},
		{"no args", func(p int) helperSpec { return helperSpec{args: []string{}, port: p} }, "argv_mismatch"},
		{"wrong tcp port", func(p int) helperSpec {
			return helperSpec{args: []string{"-L", "tcp:1", "fork-server", "server"}, port: p}
		}, "argv_mismatch"},
		{"fused -L", func(p int) helperSpec {
			return helperSpec{args: []string{"-L" + port(p), "fork-server", "server"}, port: p}
		}, "argv_mismatch"},
		{"missing server", func(p int) helperSpec {
			return helperSpec{args: []string{"-L", port(p), "fork-server"}, port: p}
		}, "argv_mismatch"},
		{"extra flag", func(p int) helperSpec {
			return helperSpec{args: append(reclaimExactArgs(p), "-a"), port: p}
		}, "argv_mismatch"},
		{"extra flag before", func(p int) helperSpec {
			return helperSpec{args: append([]string{"-a"}, reclaimExactArgs(p)...), port: p}
		}, "argv_mismatch"},
		{"reply-fd without number", func(p int) helperSpec {
			return helperSpec{args: append(reclaimExactArgs(p), "--reply-fd"), port: p}
		}, "argv_mismatch"},
		{"reply-fd non numeric", func(p int) helperSpec {
			return helperSpec{args: append(reclaimExactArgs(p), "--reply-fd", "x1"), port: p}
		}, "argv_mismatch"},
		{"reply-fd negative", func(p int) helperSpec {
			return helperSpec{args: append(reclaimExactArgs(p), "--reply-fd", "-1"), port: p}
		}, "argv_mismatch"},
		{"reply-fd trailing arg", func(p int) helperSpec {
			return helperSpec{args: append(reclaimExactArgs(p), "--reply-fd", "4", "--x"), port: p}
		}, "argv_mismatch"},
		{"reply-fd equals form", func(p int) helperSpec {
			return helperSpec{args: append(reclaimExactArgs(p), "--reply-fd=4"), port: p}
		}, "argv_mismatch"},
		{"other subcommand", func(p int) helperSpec {
			return helperSpec{args: []string{"-L", port(p), "shell", "id"}, port: p}
		}, "argv_mismatch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reclaimTestPython(t)
			p := reclaimFreePort(t)
			h := startReclaimHelper(t, tc.spec(p))
			out := runReclaim(t, runOpts{args: portStr(h)})
			requireRefused(t, out, tc.reason)
			requireStillAlive(t, h)
		})
	}
}

func TestReclaimScriptRefusesRootAndMixedUids(t *testing.T) {
	reclaimRequirePidfd(t)
	reclaimTestPython(t)
	uid := os.Getuid()
	if uid == 0 {
		t.Skip("tests must not run as root")
	}
	cases := []struct {
		name   string
		hook   map[string]any
		reason string
	}{
		{"root", map[string]any{"getuid": 0, "geteuid": 0, "getresuid": []int{0, 0, 0}}, "root_refused"},
		{"euid differs", map[string]any{"geteuid": uid + 1}, "bad_uid"},
		{"saved uid differs", map[string]any{"getresuid": []int{uid, uid, uid + 1}}, "bad_uid"},
		{"real uid differs", map[string]any{"getuid": uid + 1}, "bad_uid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startReclaimHelper(t, helperSpec{})
			out := runReclaim(t, runOpts{args: portStr(h), hook: tc.hook})
			requireRefused(t, out, tc.reason)
			requireStillAlive(t, h)
		})
	}
}

func TestReclaimScriptRefusesWhenPidfdUnsupported(t *testing.T) {
	reclaimTestPython(t)
	h := startReclaimHelper(t, helperSpec{})
	out := runReclaim(t, runOpts{args: portStr(h), hook: map[string]any{"nopidfd": true}})
	requireRefused(t, out, "no_pidfd")
	requireStillAlive(t, h)
}

func TestReclaimScriptDoesNotKillWhenParentChanged(t *testing.T) {
	reclaimRequirePidfd(t)
	reclaimTestPython(t)
	h := startReclaimHelper(t, helperSpec{})
	out := runReclaim(t, runOpts{args: portStr(h), hook: map[string]any{"shim": true, "ppid": true}})
	requireRefused(t, out, "parent_changed")
	if len(out.events("send")) != 0 {
		t.Fatalf("no signal may be sent: %v", out.log)
	}
	requireStillAlive(t, h)
}

func TestReclaimScriptRefusesAndDoesNotKillNewHolder(t *testing.T) {
	reclaimRequirePidfd(t)
	reclaimTestPython(t)
	h := startReclaimHelper(t, helperSpec{})
	out := runReclaim(t, runOpts{args: portStr(h), hook: map[string]any{"shim": true, "newholder": true, "port": h.port}})
	requireRefused(t, out, "new_holder")
	if out.result.PID == nil || *out.result.PID != h.pid {
		t.Fatalf("pid should name the original target: %q", out.raw)
	}
	if len(out.events("send")) != 1 || len(out.events("kill")) != 0 {
		t.Fatalf("exactly one SIGTERM to the original owner expected: %v", out.log)
	}
}

func TestReclaimScriptDoesNotEscalateWhenTargetIgnoresSigterm(t *testing.T) {
	reclaimRequirePidfd(t)
	reclaimTestPython(t)
	h := startReclaimHelper(t, helperSpec{mode: "ignoreterm"})
	out := runReclaim(t, runOpts{args: portStr(h), hook: map[string]any{"shim": true}})
	requireRefused(t, out, "timeout")
	if len(out.events("send")) != 1 {
		t.Fatalf("a single SIGTERM expected: %v", out.log)
	}
	if out.took > 5*time.Second {
		t.Fatalf("script must be bounded, took %v", out.took)
	}
	requireStillAlive(t, h)
	time.Sleep(300 * time.Millisecond) // 脚本已退出，不会再补杀
	requireStillAlive(t, h)
}

func TestReclaimScriptHasSelfImposedDeadline(t *testing.T) {
	reclaimRequirePidfd(t)
	reclaimTestPython(t)
	h := startReclaimHelper(t, helperSpec{})
	out := runReclaim(t, runOpts{args: portStr(h), hook: map[string]any{"slow": true}})
	requireRefused(t, out, "timeout")
	if out.took < 3*time.Second || out.took > 6*time.Second {
		t.Fatalf("alarm should fire after about 4s, took %v", out.took)
	}
	requireStillAlive(t, h)
}

// 把 SSH exec 请求交给本机 /bin/sh 执行，用来验证内嵌脚本经真实 shell 单引号包装后仍然可用。
// 子进程的 stdout 是管道，父进程是本测试进程（相当于 sshd 会话进程）。
func reclaimLocalExecHandler(nc gossh.NewChannel) {
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	for req := range reqs {
		if req.Type != "exec" {
			_ = req.Reply(false, nil)
			continue
		}
		var payload struct{ Command string }
		if gossh.Unmarshal(req.Payload, &payload) != nil {
			_ = req.Reply(false, nil)
			continue
		}
		_ = req.Reply(true, nil)
		cmd := exec.Command("/bin/sh", "-c", payload.Command)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		cmd.Stdout, cmd.Stderr = ch, ch.Stderr()
		status := uint32(0)
		if err := cmd.Run(); err != nil {
			status = 1
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				status = uint32(exitErr.ExitCode())
			}
		}
		_, _ = ch.SendRequest("exit-status", false, gossh.Marshal(struct{ Status uint32 }{status}))
		_ = ch.Close()
		return
	}
}

func TestReclaimRemoteADBEndToEndWithEmbeddedScript(t *testing.T) {
	reclaimRequirePidfd(t)
	reclaimTestPython(t)
	if reclaimADBScript == "" {
		t.Fatal("embedded script is empty")
	}
	t.Run("reclaims", func(t *testing.T) {
		fixture := newReverseSSHFixture(t)
		fixture.sessionHandler = reclaimLocalExecHandler
		target := startReclaimHelper(t, helperSpec{})
		client := reclaimFixtureClient(t, fixture)
		if err := reclaimRemoteADB(context.Background(), client, target.port); err != nil {
			t.Fatal(err)
		}
		if !target.waitExit(2 * time.Second) {
			t.Fatal("target should be gone")
		}
		ln, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(target.port))
		if err != nil {
			t.Fatalf("port should be free: %v", err)
		}
		ln.Close()
	})
	t.Run("refuses non adb", func(t *testing.T) {
		fixture := newReverseSSHFixture(t)
		fixture.sessionHandler = reclaimLocalExecHandler
		target := startReclaimHelper(t, helperSpec{exeName: "notadb"})
		client := reclaimFixtureClient(t, fixture)
		if err := reclaimRemoteADB(context.Background(), client, target.port); err == nil {
			t.Fatal("non adb listener must be refused")
		}
		requireStillAlive(t, target)
	})
	t.Run("refuses reserved port without remote work", func(t *testing.T) {
		fixture := newReverseSSHFixture(t)
		fixture.sessionHandler = reclaimLocalExecHandler
		client := reclaimFixtureClient(t, fixture)
		if err := reclaimRemoteADB(context.Background(), client, 5037); err == nil {
			t.Fatal("5037 must be refused locally")
		}
	})
}

// SSH 通道的读端关闭后（stdout 管道 POLLERR），不能再发 SIGTERM。
func TestReclaimScriptDoesNotKillWhenOutputChannelClosed(t *testing.T) {
	reclaimRequirePidfd(t)
	py := reclaimTestPython(t)
	target := startReclaimHelper(t, helperSpec{})
	src, err := os.ReadFile(reclaimTestScript(t))
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	cmd := exec.Command(py, "-I", "-c", string(src), strconv.Itoa(target.port))
	cmd.Stdout = w
	err = cmd.Run()
	w.Close()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Fatalf("script must refuse with rc 3, got %v", err)
	}
	requireStillAlive(t, target)
}

// 没有原生 os.pidfd_open 时，只允许在已确认的架构上走 ctypes 原始 syscall。
func TestReclaimScriptRawSyscallFallbackIsArchitectureGated(t *testing.T) {
	reclaimRequirePidfd(t)
	reclaimTestPython(t)
	cases := []struct {
		name, arch string
		ptr32      bool
	}{
		{"riscv64", "riscv64", false}, {"mips64", "mips64", false}, {"ppc64le", "ppc64le", false},
		{"s390x", "s390x", false}, {"i686", "i686", false}, {"empty", "", false},
		{"32-bit python on x86_64", "x86_64", true}, {"32-bit python on aarch64", "aarch64", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startReclaimHelper(t, helperSpec{})
			out := runReclaim(t, runOpts{args: portStr(h), hook: map[string]any{"arch": tc.arch, "ptr32": tc.ptr32}})
			requireRefused(t, out, "no_pidfd")
			if len(out.events("cdll")) != 0 {
				t.Fatalf("libc must not be touched on unconfirmed architecture: %v", out.log)
			}
			requireStillAlive(t, h)
		})
	}
}
