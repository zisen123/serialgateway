package tunnel

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
	gossh "golang.org/x/crypto/ssh"
)

//go:embed reclaim_adb.py
var reclaimADBScript string

const (
	adbReclaimTimeout  = 5 * time.Second
	adbReclaimCooldown = 30 * time.Second
)

func validateRemoteHostKey(fingerprint string) error {
	if fingerprint == "" {
		return nil
	}
	if !strings.HasPrefix(fingerprint, "SHA256:") {
		return fmt.Errorf("remote_host_key_sha256 must be an SSH SHA256 fingerprint")
	}
	decoded, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(fingerprint, "SHA256:"))
	if err != nil || len(decoded) != 32 {
		return fmt.Errorf("remote_host_key_sha256 must be an SSH SHA256 fingerprint")
	}
	return nil
}

func validateRemotePortPolicy(cfg config.ReverseTunnelConfig, forwards []ForwardSpec) error {
	if err := validateRemoteHostKey(cfg.RemoteHostKeySHA256); err != nil {
		return err
	}
	switch cfg.RemotePortPolicy {
	case "", "retry":
		return nil
	case "reclaim_adb":
	default:
		return fmt.Errorf("unsupported remote_port_policy %q", cfg.RemotePortPolicy)
	}
	if (cfg.Kind != "" && cfg.Kind != "tcp") || (cfg.Mode != "" && cfg.Mode != "tcp") ||
		cfg.BindAddress != "127.0.0.1" || len(forwards) != 1 ||
		forwards[0].TargetHost != "127.0.0.1" || forwards[0].TargetPort != 5037 ||
		validPort(forwards[0].RemotePort) != nil || forwards[0].RemotePort == 5037 {
		return fmt.Errorf("reclaim_adb requires a single loopback TCP forward to 127.0.0.1:5037, with remote_port different from 5037")
	}
	if cfg.RemoteHostKeySHA256 == "" {
		return fmt.Errorf("reclaim_adb requires remote_host_key_sha256 from a trusted source")
	}
	if cfg.User == "root" {
		return fmt.Errorf("reclaim_adb requires an unprivileged SSH user")
	}
	return nil
}

func pinRemoteHostKey(clientCfg *gossh.ClientConfig, fingerprint string) {
	if fingerprint == "" {
		return
	}
	clientCfg.HostKeyCallback = func(_ string, _ net.Addr, key gossh.PublicKey) error {
		if gossh.FingerprintSHA256(key) != fingerprint {
			return fmt.Errorf("remote SSH host key fingerprint mismatch")
		}
		return nil
	}
}

// 只在监听被拒绝后尝试，冷却跨重连保留；旧的通用清理始终不参与此策略。
func (t *ReverseTunnel) reclaimADB(ctx context.Context, client *gossh.Client, spec ForwardSpec) bool {
	if t.cfg.RemotePortPolicy != "reclaim_adb" || ctx.Err() != nil || !t.hasForward(spec.RemotePort) {
		return false
	}
	if err := validateRemotePortPolicy(*t.cfg, t.forwardSnapshot()); err != nil {
		t.logger.Warn("ADB port reclaim refused", "port", spec.RemotePort, "error", err)
		return false
	}
	now := time.Now()
	if !t.lastADBReclaim.IsZero() && now.Sub(t.lastADBReclaim) < adbReclaimCooldown {
		return false
	}
	t.lastADBReclaim = now
	t.logger.Warn("attempting ADB port reclaim", "port", spec.RemotePort)
	if err := reclaimRemoteADB(ctx, client, spec.RemotePort); err != nil {
		t.logger.Warn("ADB port reclaim refused or failed", "port", spec.RemotePort, "error", err)
		return false
	}
	t.logger.Info("ADB port reclaimed", "port", spec.RemotePort)
	return true
}

// 命令、端口均来自已校验的配置和内嵌脚本，远端输出不包含 argv/环境或密钥。
// 取消时关闭本轮 SSH，连 NewSession/exec 请求无应答也不能挡住 Stop。
func reclaimRemoteADB(parent context.Context, client *gossh.Client, port int) error {
	if validPort(port) != nil || port == 5037 {
		return fmt.Errorf("invalid ADB reclaim port")
	}
	ctx, cancel := context.WithTimeout(parent, adbReclaimTimeout)
	defer cancel()
	closeOnCancel := context.AfterFunc(ctx, func() { _ = client.Close() })
	defer closeOnCancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	done := make(chan error, 1)
	go func() {
		session, err := client.NewSession()
		if err != nil {
			done <- fmt.Errorf("open reclaim session: %w", err)
			return
		}
		defer session.Close()
		var output reclaimOutput
		session.Stdout, session.Stderr = &output, io.Discard
		command := "python3 -I -c '" + strings.ReplaceAll(reclaimADBScript, "'", "'\"'\"'") + "' " + strconv.Itoa(port)
		err = session.Run(command)
		var result struct {
			State  string `json:"state"`
			Reason string `json:"reason"`
		}
		if output.exceeded || json.Unmarshal(output.Bytes(), &result) != nil {
			done <- fmt.Errorf("invalid ADB reclaim response")
		} else if err != nil || result.State != "reclaimed" {
			// 只记录已知原因枚举，不回显远端自由文本。
			reason := "command_failed"
			switch result.Reason {
			case "unsupported_platform", "root_refused", "bad_uid", "no_pidfd", "no_listener",
				"conflicting_listener", "socket_uid_mismatch", "owner_unknown", "owner_ambiguous",
				"owner_unprovable", "uid_mismatch", "exe_mismatch", "argv_mismatch", "process_gone",
				"state_changed", "signal_failed", "new_holder", "timeout", "parent_changed", "hangup":
				reason = result.Reason
			}
			done <- fmt.Errorf("remote ADB reclaim refused: %s", reason)
		} else {
			done <- nil
		}
	}()
	select {
	case err := <-done:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	case <-ctx.Done():
		_ = client.Close()
		<-done
		return ctx.Err()
	}
}

type reclaimOutput struct {
	bytes.Buffer
	exceeded bool
}

func (b *reclaimOutput) Write(p []byte) (int, error) {
	const maxOutput = 1024
	n := len(p)
	remaining := maxOutput - b.Len()
	if len(p) > remaining {
		p = p[:remaining]
		b.exceeded = true
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}
