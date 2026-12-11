package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func newSSHTestKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func startSSHTestGateway(t *testing.T, cfg *ssh.ServerConfig, serve func(ssh.Channel)) (configPath, address string) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			serveSSHTestConnection(conn, cfg, serve)
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	port := listener.Addr().(*net.TCPAddr).Port
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/mappings" {
			http.NotFound(w, r)
			return
		}
		writeTestJSON(w, map[string]any{"mappings": []MappingInfo{{SerialPort: "COM3", SSHPort: port}}})
	}))
	t.Cleanup(api.Close)
	return singleServerConfig(t, t.TempDir(), api.URL), listener.Addr().String()
}

func serveSSHTestConnection(conn net.Conn, cfg *ssh.ServerConfig, serve func(ssh.Channel)) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, channels, requests, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return // Some test cases intentionally reject the host key.
	}
	go ssh.DiscardRequests(requests)
	for incoming := range channels {
		if incoming.ChannelType() != "session" {
			_ = incoming.Reject(ssh.UnknownChannelType, "expected session")
			continue
		}
		ch, reqs, err := incoming.Accept()
		if err != nil {
			return
		}
		defer ch.Close()
		for req := range reqs {
			if req.Type != "shell" {
				_ = req.Reply(false, nil)
				continue
			}
			if req.Reply(true, nil) == nil {
				serve(ch)
			}
			return
		}
	}
}

func writeSSHTestKnownHosts(t *testing.T, address string, key ssh.PublicKey) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(path, []byte(knownhosts.Line([]string{address}, key)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestIntegrationSSHAdvancedExpect(t *testing.T) {
	key := newSSHTestKey(t)
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(key)
	const text = "reach:就绪\r\n"
	firstWrite := make(chan struct{})
	config, address := startSSHTestGateway(t, cfg, func(ch ssh.Channel) {
		// Split one UTF-8 character and the match across actual client reads.
		_, _ = io.WriteString(ch, text[:len("reach:")+1])
		select {
		case <-firstWrite:
			_, _ = io.WriteString(ch, text[len("reach:")+1:])
		case <-time.After(time.Second):
		}
		_, _ = io.Copy(io.Discard, ch)
	})
	known := writeSSHTestKnownHosts(t, address, key.PublicKey())
	var stderr bytes.Buffer
	stdout := &sshTestOutput{firstWrite: firstWrite}
	code := runWithInput([]string{"--config", config, "ssh", "board", "--known-hosts", known, "--expect", "reach:就绪", "--duration", "1"}, nil, stdout, &stderr)
	if code != ExitOK || stdout.String() != text {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}

	code, _, message := runCLI(t, "--config", config, "ssh", "board", "--known-hosts", known, "--expect", "missing", "--duration", "0.1")
	if code != ExitRemote || !strings.Contains(message, "超时") {
		t.Fatalf("no match: code = %d, stderr = %q", code, message)
	}
}

type sshTestOutput struct {
	bytes.Buffer
	firstWrite chan struct{}
}

func (w *sshTestOutput) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	if w.firstWrite != nil {
		close(w.firstWrite)
		w.firstWrite = nil
	}
	return n, err
}

func TestIntegrationSSHAdvancedLog(t *testing.T) {
	key := newSSHTestKey(t)
	cfg := &ssh.ServerConfig{PasswordCallback: func(meta ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
		if meta.User() != "operator" || string(password) != "test-secret" {
			return nil, fmt.Errorf("invalid credentials")
		}
		return nil, nil
	}}
	cfg.AddHostKey(key)
	// Have the server echo the piped input before closing normally. The log
	// must retain invalid UTF-8 as well as NUL and CR, unlike the display.
	config, _ := startSSHTestGateway(t, cfg, func(ch ssh.Channel) {
		_, _ = io.Copy(ch, ch)
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{}))
	})
	t.Setenv("SGW_TEST_SSH_PASSWORD", "test-secret")
	path := filepath.Join(t.TempDir(), "serial.raw")
	pin := ssh.FingerprintSHA256(key.PublicKey())
	args := []string{"--config", config, "ssh", "COM3", "--user", "operator", "--log", path, "--expected-host-key", pin, "--password-env", "SGW_TEST_SSH_PASSWORD"}
	var stdout, stderr bytes.Buffer
	raw := []byte("\xff\x00serial\r\n")
	code := runWithInput(args, bytes.NewReader(raw), &stdout, &stderr)
	if code != ExitOK || stdout.String() != "�\x00serial\r\n" {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	if code, _, stderr := runCLI(t, args...); code != ExitUsage || !strings.Contains(stderr, "不覆盖") {
		t.Fatalf("existing log: code = %d, stderr = %q", code, stderr)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("raw log = %q, want %q, err = %v", got, raw, err)
	}
}

func TestIntegrationSSHAdvancedTrustAndDuration(t *testing.T) {
	key := newSSHTestKey(t)
	cfg := &ssh.ServerConfig{PasswordCallback: func(meta ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
		if meta.User() != "root" || len(password) != 0 {
			return nil, fmt.Errorf("invalid credentials")
		}
		return nil, nil
	}}
	cfg.AddHostKey(key)
	config, address := startSSHTestGateway(t, cfg, func(ch ssh.Channel) {
		_, _ = io.WriteString(ch, "serial output\r\n")
		_, _ = io.Copy(ch, ch)
	})
	otherKey := newSSHTestKey(t).PublicKey()
	badHosts := writeSSHTestKnownHosts(t, address, otherKey)
	goodHosts := writeSSHTestKnownHosts(t, address, key.PublicKey())
	pin := ssh.FingerprintSHA256(key.PublicKey())
	badPin := ssh.FingerprintSHA256(otherKey)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	base := []string{"--config", config, "ssh", "COM3", "--duration", "0.3"}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"unknown host", nil, "主机密钥未知"},
		{"wrong known key", []string{"--known-hosts", badHosts}, "主机密钥不匹配"},
		{"wrong pin overrides known key", []string{"--expected-host-key", badPin, "--known-hosts", goodHosts}, "指纹不匹配"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := runCLI(t, append(base, tc.args...)...)
			if code != ExitConnect || !strings.Contains(stderr, tc.want) || !strings.Contains(stderr, "核实指纹") {
				t.Fatalf("code = %d, stderr = %q", code, stderr)
			}
		})
	}
	var stdout, stderr bytes.Buffer
	started := time.Now()
	code := runWithInput(append(base, "--expected-host-key", pin, "--known-hosts", badHosts, "--json"), strings.NewReader("must not be sent"), &stdout, &stderr)
	if elapsed := time.Since(started); elapsed < 300*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("duration ran for %v", elapsed)
	}
	if code != ExitOK || !strings.Contains(stdout.String(), `"ok":true`) || stderr.String() != "serial output\r\n" {
		t.Fatalf("pin override or timed read: code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
}

func TestIntegrationSSHAdvancedStdinEOF(t *testing.T) {
	key := newSSHTestKey(t)
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(key)
	config, address := startSSHTestGateway(t, cfg, func(ch ssh.Channel) {
		_, _ = io.WriteString(ch, "hello\r\n")
		// Like the gateway: keep the channel open after the client's stdin EOF.
		_, _ = io.Copy(io.Discard, ch)
		time.Sleep(2 * time.Second)
	})
	known := writeSSHTestKnownHosts(t, address, key.PublicKey())
	var stdout, stderr bytes.Buffer
	started := time.Now()
	code := runWithInput([]string{"--config", config, "ssh", "board", "--known-hosts", known}, strings.NewReader("help\n"), &stdout, &stderr)
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("stdin EOF did not finish the session: %v", elapsed)
	}
	if code != ExitOK || !strings.Contains(stdout.String(), "hello") {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
}
