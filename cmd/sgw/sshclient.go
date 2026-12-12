package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const defaultSSHExpectTimeout = 30 * time.Second

// stdinIdleGrace is how long the capture waits for late output after local
// stdin reaches EOF. The gateway keeps the SSH channel open after stdin EOF,
// so the client has to decide when a piped session is finished.
const stdinIdleGrace = 1500 * time.Millisecond

type sshOptions struct {
	user, password  string
	logPath         string
	knownHosts, pin string
	duration        time.Duration
	expect          *regexp.Regexp
	sendSpaces      bool
	readyMarker     string // Empty when the ready marker is not requested.
}

// defaultSendSpacesDuration matches serial_ssh.py: a bare capture window.
const defaultSendSpacesDuration = 10 * time.Second

// Space pump used to interrupt a zero-delay boot: U-Boot stops autoboot on any
// serial input, and a steady trickle also keeps the console from idling out.
const (
	spacePumpInterval = 3 * time.Millisecond
	spacePumpCount    = 32
)

func (d *driver) parseSSHOptions(extra []string) (*sshOptions, *CLIError) {
	present := func(name string) bool { return len(d.p.flags(name)) > 0 || d.p.bool(name) }
	if !present("log") && !present("duration") && !present("expect") && !present("known-hosts") &&
		!present("expected-host-key") && !present("send-spaces") && !present("ready-marker") {
		if present("password-env") {
			return nil, usageError("--password-env 需要同时指定 SSH 高级选项", "例如 --known-hosts 或 --expected-host-key")
		}
		return nil, nil
	}
	if len(extra) > 0 {
		return nil, usageError("SSH 高级模式不接受透传的 ssh 参数", "移除额外的位置参数和 -- 后的参数，或使用系统 ssh 模式")
	}
	opts := &sshOptions{user: strings.TrimSpace(d.flag("user"))}
	if opts.user == "" {
		opts.user = "root"
	}
	if present("duration") {
		seconds, err := strconv.ParseFloat(d.flag("duration"), 64)
		nanos := seconds * float64(time.Second)
		if err != nil || !(nanos >= 1 && nanos < float64(1<<63)) {
			return nil, usageError("--duration 必须是可表示的有限正数（秒）", "例如 --duration 0.5")
		}
		opts.duration = time.Duration(nanos)
	}
	if present("expect") {
		expect, err := regexp.Compile(d.flag("expect"))
		if err != nil {
			return nil, usageError("--expect 正则无效: "+err.Error(), "")
		}
		opts.expect = expect
		if opts.duration == 0 {
			opts.duration = defaultSSHExpectTimeout
		}
	}
	if present("log") {
		opts.logPath = expandHome(d.flag("log"))
		if opts.logPath == "" {
			return nil, usageError("--log 需要文件路径", "只读采集可加 --duration 定时退出")
		}
	}
	if present("ready-marker") {
		opts.readyMarker = d.flag("ready-marker")
		if strings.TrimSpace(opts.readyMarker) == "" {
			return nil, usageError("--ready-marker 需要非空文本", "例如 --ready-marker=BOOT>")
		}
	}
	if present("send-spaces") {
		opts.sendSpaces = true
		if opts.duration == 0 {
			opts.duration = defaultSendSpacesDuration
		}
	}
	if present("expected-host-key") {
		pin, ok := strings.CutPrefix(d.flag("expected-host-key"), "SHA256:")
		pin = strings.TrimSuffix(pin, "=")
		decoded, err := base64.RawStdEncoding.DecodeString(pin)
		if !ok || len(pin) != 43 || err != nil || len(decoded) != 32 {
			return nil, usageError("--expected-host-key 需要 OpenSSH SHA256:... 指纹", "从独立可信来源核实指纹后再连接")
		}
		opts.pin = "SHA256:" + pin
	} else if present("known-hosts") {
		opts.knownHosts = expandHome(d.flag("known-hosts"))
		if opts.knownHosts == "" {
			return nil, usageError("--known-hosts 需要文件路径", "")
		}
	}
	if present("password-env") {
		var ok bool
		opts.password, ok = os.LookupEnv(d.flag("password-env"))
		if !ok {
			return nil, usageError("--password-env 指定的环境变量未设置", "")
		}
	}
	return opts, nil
}

type sshHostKeyError struct{ message string }

func (e *sshHostKeyError) Error() string { return e.message }

func (opts *sshOptions) hostKeyCallback() (ssh.HostKeyCallback, *CLIError) {
	if opts.pin != "" {
		return func(host string, _ net.Addr, key ssh.PublicKey) error {
			if actual := ssh.FingerprintSHA256(key); actual != opts.pin {
				return &sshHostKeyError{fmt.Sprintf("%s 的 SSH 主机密钥指纹不匹配（收到 %s）", host, actual)}
			}
			return nil
		}, nil
	}

	path := opts.knownHosts
	usingDefault := path == ""
	if usingDefault {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, configError("读取主目录失败: "+err.Error(), "可用 --known-hosts 指定文件")
		}
		path = filepath.Join(home, ".ssh", "known_hosts")
	}
	check, err := knownhosts.New(path)
	if usingDefault && errors.Is(err, os.ErrNotExist) {
		check, err = knownhosts.New()
	}
	if err != nil {
		return nil, configError("加载 known_hosts 失败: "+err.Error(), "检查文件是否存在且格式正确")
	}
	return func(host string, remote net.Addr, key ssh.PublicKey) error {
		err := check(host, remote, key)
		if err == nil {
			return nil
		}
		var mismatch *knownhosts.KeyError
		actual := ssh.FingerprintSHA256(key)
		if errors.As(err, &mismatch) {
			problem := "主机密钥不匹配"
			if len(mismatch.Want) == 0 {
				problem = "主机密钥未知"
			}
			return &sshHostKeyError{fmt.Sprintf("%s 的 SSH %s（收到 %s）", host, problem, actual)}
		}
		return &sshHostKeyError{fmt.Sprintf("%s 的 SSH 主机密钥验证失败（收到 %s）: %v", host, actual, err)}
	}, nil
}

func (d *driver) runAdvancedSSH(host string, port int, opts *sshOptions) (result *CLIError) {
	verifyHost, cerr := opts.hostKeyCallback()
	if cerr != nil {
		return cerr
	}
	out := sshCapture{display: d.stdout, expect: opts.expect}
	if d.json {
		out.display = d.stderr // Keep stdout reserved for the JSON result.
	}
	if opts.logPath != "" {
		log, err := os.OpenFile(opts.logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return configError("无法创建原始日志（不覆盖已有文件）: "+err.Error(), "检查路径或选择新文件名")
		}
		defer func() {
			if err := log.Close(); err != nil && result == nil {
				result = remoteError("关闭原始日志失败: "+err.Error(), "检查磁盘状态")
			}
		}()
		out.log = log // Direct writes; there is no user-space log buffer to flush.
	}

	address := net.JoinHostPort(host, strconv.Itoa(port))
	deadline := time.Now().Add(d.httpTimeout())
	dialer := net.Dialer{Deadline: deadline}
	conn, err := dialer.Dial("tcp", address)
	if err != nil {
		return connectError("无法连接 SSH: "+err.Error(), "检查网络和映射的 ssh_port")
	}
	// Closing the transport also releases a blocked SSH channel read/write.
	defer conn.Close()
	if err := conn.SetDeadline(deadline); err != nil {
		return connectError("无法设置 SSH 建连超时: "+err.Error(), "")
	}
	sshConn, channels, requests, err := ssh.NewClientConn(conn, address, &ssh.ClientConfig{
		User:            opts.user,
		Auth:            []ssh.AuthMethod{ssh.Password(opts.password)}, // x/crypto tries “none” before this fallback.
		HostKeyCallback: verifyHost,
	})
	if err != nil {
		var hostKeyErr *sshHostKeyError
		if errors.As(err, &hostKeyErr) {
			return connectError(hostKeyErr.Error(), "从独立可信来源核实指纹，再使用 --expected-host-key 或正确的 --known-hosts 文件")
		}
		return connectError("SSH 握手或认证失败: "+err.Error(), "检查网络、用户名和密码")
	}
	client := ssh.NewClient(sshConn, channels, requests)
	session, err := client.NewSession()
	if err != nil {
		return connectError("打开 SSH 会话失败: "+err.Error(), "")
	}
	stdinPipe, err := session.StdinPipe()
	if err != nil {
		return connectError("打开 SSH 输入通道失败: "+err.Error(), "")
	}
	var stdinEOF chan struct{}
	if opts.duration == 0 {
		stdinEOF = make(chan struct{})
		// Pump stdin manually so EOF can start the idle grace window: the
		// gateway keeps the channel open after stdin EOF, unlike a real shell.
		go func() {
			_, _ = io.Copy(stdinPipe, d.stdin)
			_ = stdinPipe.Close()
			close(stdinEOF)
		}()
	}
	// Without a duration the remote input stays open: no stdin copy and no EOF.
	chunks := make(chan []byte)
	stop := make(chan struct{})
	defer close(stop)
	writer := sshOutputWriter{chunks: chunks, stop: stop}
	session.Stdout, session.Stderr = writer, writer
	if err := session.Shell(); err != nil {
		return connectError("启动 SSH shell 失败: "+err.Error(), "")
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return connectError("无法清除 SSH 建连超时: "+err.Error(), "")
	}
	if opts.readyMarker != "" {
		// The caller starts an approved reset only after seeing this marker, so
		// it must reach stderr before any captured serial output.
		if _, err := fmt.Fprintln(d.stderr, opts.readyMarker); err != nil {
			return remoteError("打印就绪标记失败: "+err.Error(), "")
		}
	}
	var spacesErr chan error
	if opts.sendSpaces {
		spacesErr = make(chan error, 1)
		go pumpSpaces(stdinPipe, stop, spacesErr)
	}
	wait := make(chan error, 1)
	go func() { wait <- session.Wait() }()
	return out.read(chunks, wait, opts.duration, stdinEOF, spacesErr, func() { _ = client.Close() })
}

// pumpSpaces writes spaces until stop closes or the channel rejects input.
func pumpSpaces(w io.Writer, stop <-chan struct{}, errs chan<- error) {
	chunk := bytes.Repeat([]byte{' '}, spacePumpCount)
	ticker := time.NewTicker(spacePumpInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if _, err := w.Write(chunk); err != nil {
				errs <- err
				return
			}
		}
	}
}

// Session drains stdout and stderr with separate io.Copy calls. Hand off each
// chunk to one consumer so logging, decoding and matching happen serially.
type sshOutputWriter struct {
	chunks chan<- []byte
	stop   <-chan struct{}
}

func (w sshOutputWriter) Write(p []byte) (int, error) {
	select {
	case w.chunks <- bytes.Clone(p):
		return len(p), nil
	case <-w.stop:
		return 0, io.ErrClosedPipe
	}
}

type sshCapture struct {
	log, display io.Writer
	expect       *regexp.Regexp
	observed     []byte
	partialUTF8  []byte
}

func (out *sshCapture) read(chunks <-chan []byte, wait <-chan error, duration time.Duration, stdinEOF <-chan struct{}, inputErr <-chan error, shutdown func()) *CLIError {
	var timeout <-chan time.Time
	if duration > 0 {
		timer := time.NewTimer(duration)
		defer timer.Stop()
		timeout = timer.C
	}
	var idle *time.Timer
	var idleC <-chan time.Time
	defer func() {
		if idle != nil {
			idle.Stop()
		}
	}()
	for {
		select {
		case p := <-chunks:
			if matched, err := out.consume(p, false); matched || err != nil {
				return err
			}
			if idle != nil {
				idle.Reset(stdinIdleGrace)
			}
		case <-stdinEOF:
			stdinEOF = nil
			idle = time.NewTimer(stdinIdleGrace)
			idleC = idle.C
		case <-idleC:
			// Local input is done and the gateway will not close the channel.
			shutdown()
			return nil
		case err := <-inputErr:
			return connectError("向 SSH 会话发送空格失败: "+err.Error(), "检查串口映射是否可用")
		case <-timeout:
			if matched, err := out.consume(nil, true); matched || err != nil {
				return err
			}
			if out.expect != nil {
				return remoteError("SSH 采集超时，未匹配 --expect", "检查预期输出或增加 --duration")
			}
			return nil
		case err := <-wait:
			if matched, cerr := out.consume(nil, true); matched || cerr != nil {
				return cerr
			}
			var status *ssh.ExitError
			if errors.As(err, &status) {
				return remoteError("SSH 会话退出: "+status.Error(), "")
			}
			// A serial bridge usually closes the channel without an exit-status
			// request; that is a normal end, not a transport failure.
			var missing *ssh.ExitMissingError
			if errors.As(err, &missing) {
				return nil
			}
			if err != nil {
				return connectError("SSH 会话中断: "+err.Error(), "检查串口映射和网络连接")
			}
			if out.expect != nil {
				return remoteError("SSH 会话结束，未匹配 --expect", "检查预期输出")
			}
			return nil
		}
	}
}

func (out *sshCapture) consume(raw []byte, final bool) (bool, *CLIError) {
	if len(raw) > 0 && out.log != nil {
		if _, err := out.log.Write(raw); err != nil {
			return false, remoteError("写入原始 SSH 日志失败: "+err.Error(), "检查磁盘状态")
		}
	}
	data := raw
	if len(out.partialUTF8) > 0 {
		data = append(out.partialUTF8, raw...)
		out.partialUTF8 = nil
	}
	if !utf8.Valid(data) {
		var text []byte
		for len(data) > 0 && (final || utf8.FullRune(data)) {
			r, size := utf8.DecodeRune(data)
			text = utf8.AppendRune(text, r)
			data = data[size:]
		}
		out.partialUTF8 = bytes.Clone(data)
		data = text
	}
	if len(data) == 0 {
		return false, nil
	}
	if _, err := out.display.Write(data); err != nil {
		return false, remoteError("写入 SSH 文本输出失败: "+err.Error(), "")
	}
	if out.expect != nil {
		out.observed = append(out.observed, data...)
		return out.expect.Match(out.observed), nil
	}
	return false, nil
}
