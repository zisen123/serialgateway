package config

import (
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

type GatewayConfig struct {
	// Host 是 HTTP API 的监听地址；为空时保持历史行为，监听所有地址。
	Host     string `yaml:"host" json:"host"`
	HTTPPort int    `yaml:"http_port" json:"http_port"`
}

type SerialDefaults struct {
	Baudrate           int           `yaml:"baudrate" json:"baudrate"`
	Timeout            time.Duration `yaml:"timeout" json:"timeout"`
	ByteSize           int           `yaml:"bytesize" json:"bytesize"`
	Parity             string        `yaml:"parity" json:"parity"`
	StopBits           float64       `yaml:"stopbits" json:"stopbits"`
	WriteTimeout       time.Duration `yaml:"write_timeout" json:"write_timeout"`
	ExecSilenceTimeout time.Duration `yaml:"exec_silence_timeout" json:"exec_silence_timeout"`
	ExecMaxDuration    time.Duration `yaml:"exec_max_duration" json:"exec_max_duration"`
}

// SerialDiscoveryConfig 自动发现只创建映射，不主动打开串口，也不移除拔出的设备。
type SerialDiscoveryConfig struct {
	Enabled      bool          `yaml:"enabled" json:"enabled"`
	ScanInterval time.Duration `yaml:"scan_interval" json:"scan_interval"`
	Exclude      []string      `yaml:"exclude" json:"exclude"`
}

// ADBServerConfig 仅控制网关启动时的本机 ADB 检查，不管理共享 server 的停止。
type ADBServerConfig struct {
	Disabled       bool          `yaml:"disabled" json:"disabled"`
	Executable     string        `yaml:"executable" json:"executable"`
	StartupTimeout time.Duration `yaml:"startup_timeout" json:"startup_timeout"`
}

func (c *ADBServerConfig) UnmarshalYAML(value *yaml.Node) error {
	var raw struct {
		Disabled       bool   `yaml:"disabled"`
		Executable     string `yaml:"executable"`
		StartupTimeout string `yaml:"startup_timeout"`
	}
	if err := value.Decode(&raw); err != nil {
		return err
	}
	c.Disabled, c.Executable = raw.Disabled, raw.Executable
	c.StartupTimeout = 0
	if raw.StartupTimeout != "" {
		duration, err := time.ParseDuration(raw.StartupTimeout)
		if err != nil {
			return err
		}
		c.StartupTimeout = duration
	}
	return nil
}

type SSHAuth struct {
	Type       string   `yaml:"type" json:"type"`
	Password   string   `yaml:"password" json:"password"`
	PublicKeys []string `yaml:"public_keys" json:"public_keys"`
}

type SSHConfig struct {
	BasePort int `yaml:"base_port" json:"base_port"`
	// BindAddress 是串口 SSH 服务的监听地址；为空时保持历史行为，监听所有地址。
	BindAddress string  `yaml:"bind_address" json:"bind_address"`
	Auth        SSHAuth `yaml:"auth" json:"auth"`
}

type ReconnectConfig struct {
	InitialInterval          time.Duration `yaml:"initial_interval" json:"initial_interval"`
	MaxInterval              time.Duration `yaml:"max_interval" json:"max_interval"`
	DiscardInputOnDisconnect bool          `yaml:"discard_input_on_disconnect" json:"discard_input_on_disconnect"`
}

type RingBufferConfig struct {
	MaxLines int `yaml:"max_lines" json:"max_lines"`
	MaxBytes int `yaml:"max_bytes" json:"max_bytes"`
}

type PortConfig struct {
	Device   string `yaml:"device" json:"device"`
	Baudrate int    `yaml:"baudrate" json:"baudrate"`
}

type ReverseTunnelConfig struct {
	// Name 是隧道的稳定标识；旧配置未命名时按列表位置生成。
	// 通过热加载新增的列表条目需要显式设置唯一名称。
	Name string `yaml:"name" json:"name"`
	// Kind selects behavior: "" / "tcp" (default) is a single remote_port ->
	// target_host:local_port reverse forward; "serial_ssh" auto-derives one
	// forward per configured COM port from ports + ssh.base_port (like
	// serial_ssh_tunnel); "local_forward" is the SSH -L direction — listen on
	// bind_address:local_port on this machine and forward to target_host:remote_port
	// dialed from the server side.
	Kind                string `yaml:"kind"                    json:"kind"`
	Host                string `yaml:"host"                    json:"host"`
	Port                int    `yaml:"port"                    json:"port"`
	User                string `yaml:"user"                    json:"user"`
	Password            string `yaml:"password"                json:"password"`
	PrivateKeyFile      string `yaml:"private_key_file"        json:"private_key_file"`
	RemotePort          int    `yaml:"remote_port"             json:"remote_port"`
	RemotePortPolicy    string `yaml:"remote_port_policy"      json:"remote_port_policy"`
	RemoteHostKeySHA256 string `yaml:"remote_host_key_sha256" json:"remote_host_key_sha256"`
	TargetHost          string `yaml:"target_host"             json:"target_host"`
	LocalPort           int    `yaml:"local_port"              json:"local_port"`
	BindAddress         string `yaml:"bind_address"            json:"bind_address"`
	Mode                string `yaml:"mode"                    json:"mode"`
	TargetUser          string `yaml:"target_user"             json:"target_user"`
	TargetPassword      string `yaml:"target_password"         json:"target_password"`
	TargetPrivateKey    string `yaml:"target_private_key_file" json:"target_private_key_file"`
}

type FileRecordingConfig struct {
	OutputDir  string `yaml:"output_dir"  json:"output_dir"`
	MaxSizeMB  int    `yaml:"max_size_mb" json:"max_size_mb"`
	TrimSizeMB int    `yaml:"trim_size_mb" json:"trim_size_mb"`
}

type LoggingConfig struct {
	Level      string `yaml:"level" json:"level"`
	Format     string `yaml:"format" json:"format"`
	Output     string `yaml:"output" json:"output"`
	FilePath   string `yaml:"file_path" json:"file_path"`
	MaxSizeMB  int    `yaml:"max_size_mb" json:"max_size_mb"`
	MaxAgeDays int    `yaml:"max_age_days" json:"max_age_days"`
	MaxBackups int    `yaml:"max_backups" json:"max_backups"`
	Compress   bool   `yaml:"compress" json:"compress"`
}

type Config struct {
	Gateway          GatewayConfig         `yaml:"gateway" json:"gateway"`
	SerialDefaults   SerialDefaults        `yaml:"serial_defaults" json:"serial_defaults"`
	SerialDiscovery  SerialDiscoveryConfig `yaml:"serial_discovery" json:"serial_discovery"`
	RingBuffer       RingBufferConfig      `yaml:"ring_buffer" json:"ring_buffer"`
	SSH              SSHConfig             `yaml:"ssh" json:"ssh"`
	Reconnect        ReconnectConfig       `yaml:"reconnect" json:"reconnect"`
	ReverseTunnel    ReverseTunnelConfig   `yaml:"reverse_tunnel" json:"reverse_tunnel"`
	AdbReverseTunnel ReverseTunnelConfig   `yaml:"adb_reverse_tunnel" json:"adb_reverse_tunnel"`
	ADBServer        ADBServerConfig       `yaml:"adb_server" json:"adb_server"`
	// SerialSSHTunnel exposes every configured COM port's serial-SSH server on the
	// remote host over one connection. Only the connection fields (host/port/user/
	// password/private_key_file/bind_address) are used; the per-port remote/target/
	// local ports are auto-derived from Ports + SSH.BasePort at startup, so those
	// fields on this struct are ignored.
	// Runtime 热加载新增串口时只为增量端口建立子连接，保留原转发。
	SerialSSHTunnel ReverseTunnelConfig `yaml:"serial_ssh_tunnel" json:"serial_ssh_tunnel"`
	// ReverseTunnels holds an arbitrary number of additional reverse tunnels,
	// on top of the three named ones above. Each entry is a single-forward
	// tunnel by default; set kind: "serial_ssh" to auto-derive per-COM-port
	// forwards. Entries with an empty host are skipped.
	ReverseTunnels []ReverseTunnelConfig `yaml:"reverse_tunnels" json:"reverse_tunnels"`
	FileRecording  FileRecordingConfig   `yaml:"file_recording" json:"file_recording"`
	Logging        LoggingConfig         `yaml:"logging" json:"logging"`
	Ports          []PortConfig          `yaml:"ports" json:"ports"`
}

func Load(path string) (*Config, error) {
	cfg := &Config{}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			applyDefaults(cfg)
			return cfg, nil
		}
		return nil, err
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, err
	}
	applyDefaults(cfg)
	return cfg, nil
}

func ApplyDefaults(cfg *Config) {
	applyDefaults(cfg)
}

func applyDefaults(cfg *Config) {
	if cfg.Gateway.HTTPPort == 0 {
		cfg.Gateway.HTTPPort = 8080
	}
	if cfg.SerialDefaults.Baudrate == 0 {
		cfg.SerialDefaults.Baudrate = 115200
	}
	if cfg.SerialDefaults.Timeout == 0 {
		cfg.SerialDefaults.Timeout = 5 * time.Second
	}
	if cfg.SerialDefaults.ByteSize == 0 {
		cfg.SerialDefaults.ByteSize = 8
	}
	if cfg.SerialDefaults.Parity == "" {
		cfg.SerialDefaults.Parity = "N"
	}
	if cfg.SerialDefaults.StopBits == 0 {
		cfg.SerialDefaults.StopBits = 1
	}
	if cfg.SerialDefaults.WriteTimeout == 0 {
		cfg.SerialDefaults.WriteTimeout = 10 * time.Second
	}
	if cfg.SerialDefaults.ExecSilenceTimeout == 0 {
		cfg.SerialDefaults.ExecSilenceTimeout = 5 * time.Second
	}
	if cfg.SerialDefaults.ExecMaxDuration == 0 {
		cfg.SerialDefaults.ExecMaxDuration = 30 * time.Second
	}
	if cfg.ADBServer.StartupTimeout <= 0 {
		cfg.ADBServer.StartupTimeout = 10 * time.Second
	}
	if cfg.SerialDiscovery.ScanInterval <= 0 {
		cfg.SerialDiscovery.ScanInterval = 5 * time.Second
	}
	if cfg.RingBuffer.MaxLines == 0 {
		cfg.RingBuffer.MaxLines = 100000
	}
	if cfg.RingBuffer.MaxBytes == 0 {
		cfg.RingBuffer.MaxBytes = 10485760
	}
	if cfg.SSH.BasePort == 0 {
		cfg.SSH.BasePort = 2200
	}
	if cfg.SSH.Auth.Type == "" {
		cfg.SSH.Auth.Type = "password"
	}

	if cfg.Reconnect.InitialInterval == 0 {
		cfg.Reconnect.InitialInterval = 1 * time.Second
	}
	if cfg.Reconnect.MaxInterval == 0 {
		cfg.Reconnect.MaxInterval = 30 * time.Second
	}

	if cfg.ReverseTunnel.Host != "" {
		if cfg.ReverseTunnel.Port == 0 {
			cfg.ReverseTunnel.Port = 22
		}
		if cfg.ReverseTunnel.User == "" {
			cfg.ReverseTunnel.User = "root"
		}
		if cfg.ReverseTunnel.RemotePort == 0 {
			cfg.ReverseTunnel.RemotePort = 18080
		}
		if cfg.ReverseTunnel.TargetHost == "" {
			cfg.ReverseTunnel.TargetHost = "127.0.0.1"
		}
		if cfg.ReverseTunnel.Mode == "" {
			cfg.ReverseTunnel.Mode = "tcp"
		}
		if cfg.ReverseTunnel.LocalPort == 0 {
			cfg.ReverseTunnel.LocalPort = cfg.Gateway.HTTPPort
		}
		if cfg.ReverseTunnel.BindAddress == "" {
			cfg.ReverseTunnel.BindAddress = "0.0.0.0"
		}
	}

	if cfg.AdbReverseTunnel.Host != "" {
		if cfg.AdbReverseTunnel.Port == 0 {
			cfg.AdbReverseTunnel.Port = 22
		}
		if cfg.AdbReverseTunnel.User == "" {
			cfg.AdbReverseTunnel.User = "root"
		}
		if cfg.AdbReverseTunnel.RemotePort == 0 {
			cfg.AdbReverseTunnel.RemotePort = 15037
		}
		if cfg.AdbReverseTunnel.TargetHost == "" {
			cfg.AdbReverseTunnel.TargetHost = "127.0.0.1"
		}
		if cfg.AdbReverseTunnel.Mode == "" {
			cfg.AdbReverseTunnel.Mode = "tcp"
		}
		if cfg.AdbReverseTunnel.LocalPort == 0 {
			cfg.AdbReverseTunnel.LocalPort = 5037
		}
		if cfg.AdbReverseTunnel.BindAddress == "" {
			cfg.AdbReverseTunnel.BindAddress = "0.0.0.0"
		}
	}

	if cfg.SerialSSHTunnel.Host != "" {
		if cfg.SerialSSHTunnel.Port == 0 {
			cfg.SerialSSHTunnel.Port = 22
		}
		if cfg.SerialSSHTunnel.User == "" {
			cfg.SerialSSHTunnel.User = "root"
		}
		if cfg.SerialSSHTunnel.BindAddress == "" {
			cfg.SerialSSHTunnel.BindAddress = "0.0.0.0"
		}
		// RemotePort/LocalPort/TargetHost/Mode are intentionally left unset:
		// per-port forwards are derived from cfg.Ports + cfg.SSH.BasePort at startup.
	}

	for i := range cfg.ReverseTunnels {
		rt := &cfg.ReverseTunnels[i]
		if rt.Host == "" {
			continue
		}
		if rt.Port == 0 {
			rt.Port = 22
		}
		if rt.User == "" {
			rt.User = "root"
		}
		if rt.Mode == "" {
			rt.Mode = "tcp"
		}
		if rt.BindAddress == "" {
			rt.BindAddress = "0.0.0.0"
		}
		// serial_ssh entries derive TargetHost per forward; single-forward
		// entries default it to localhost. RemotePort/LocalPort have no
		// meaningful default for generic tunnels and must be set explicitly.
		if rt.Kind != "serial_ssh" && rt.TargetHost == "" {
			rt.TargetHost = "127.0.0.1"
		}
	}

	if cfg.Logging.Level == "" {
		cfg.Logging.Level = "info"
	}
	if cfg.Logging.Format == "" {
		cfg.Logging.Format = "text"
	}
	if cfg.Logging.Output == "" {
		cfg.Logging.Output = "stdout"
	}
	if cfg.Logging.FilePath == "" {
		cfg.Logging.FilePath = "gateway.log"
	}
	if cfg.Logging.MaxSizeMB == 0 {
		cfg.Logging.MaxSizeMB = 100
	}
	if cfg.Logging.MaxAgeDays == 0 {
		cfg.Logging.MaxAgeDays = 30
	}
	if cfg.Logging.MaxBackups == 0 {
		cfg.Logging.MaxBackups = 7
	}

	if cfg.FileRecording.OutputDir == "" {
		cfg.FileRecording.OutputDir = "./serial_logs"
	}
	if cfg.FileRecording.MaxSizeMB == 0 {
		cfg.FileRecording.MaxSizeMB = 1024
	}
	if cfg.FileRecording.TrimSizeMB == 0 {
		cfg.FileRecording.TrimSizeMB = 100
	}
}
