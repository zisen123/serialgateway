# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project

SerialGateway maps physical COM serial ports to SSH listening ports and exposes an HTTP REST API for management and history queries. Written in Go, Windows-primary (uses COM ports).

## Commands

```powershell
# Build
go build -o serial-gateway.exe ./cmd/serial-gateway/

# Run (config defaults to serial-gateway.yaml)
.\serial-gateway.exe --config serial-gateway.yaml
.\serial-gateway.exe --http-port 8080   # override HTTP port

# Tests
go test ./...                            # all unit tests
go test ./internal/serial/...            # one package
go test ./internal/serial/ -run TestRingBuffer   # single test
go test ./tests/ -run TestHTTPAPIPortsEndpoint    # integration tests (spin up in-process gateway)

# Real-port / live-gateway tests — skip unless the gateway is running against a real COM port
go test ./tests/ -run TestRealPortSSHConnection   # needs SG_TEST_PORT / SG_TEST_SSH_PORT or defaults COM3/2203
go test ./tests/ -run TestSSHEchoImmediate       # needs gateway running on 2203
```

Unit/integration tests in `tests/` use an in-process virtual serial device (`tests/vserial`); the `TestRealPort*` and `TestSSHEcho*` tests skip gracefully if no live gateway/port is available.

## Architecture

Entry point: `cmd/serial-gateway/main.go` — loads config, initializes structured logger, creates a `core.PortManager`, optionally starts reverse SSH tunnels (`tunnel.ReverseTunnel`), then starts the HTTP gateway and waits on SIGINT.

### Port mapping rule
SSH port = `cfg.SSH.BasePort` + COM number (COM3 → 2203, COM25 → 2225). Computed in `internal/ssh.PortMapping`. This is the central invariant connecting config, SSH servers, and tests.

### Layered packages (all under `internal/`)

- **`config`** — YAML schema + `Load`/`applyDefaults`. Durations are parsed from strings (e.g. `5s`). Missing config file is not an error: defaults are applied and an empty config is returned.
- **`serial`** — the core I/O engine:
  - `SerialSession` (`session.go`) owns the open COM port. Concurrency model: a single `writeCh chan WriteRequest` serializes writes; a broadcast fan-out via `subscribers` (each subscriber is `chan string`) delivers read lines to all listeners (SSH clients, HTTP `/exec` SSE, recorder). A `RingBuffer` (`ringbuffer.go`) keeps recent history (line + timestamp + seq) bounded by `max_lines`/`max_bytes`. Reconnect logic with exponential backoff lives here, governed by `cfg.Reconnect`.
  - `port.go` enumerates COM ports via `go.bug.st/serial/enumerator`.
- **`ssh`** — per-device `SSHServer` (gliderlabs/ssh) wrapping a `SerialSession`. `handler.go` bridges the SSH session to the serial session: stdout from serial → SSH client, stdin from SSH client → serial `writeCh`. Host key is generated/loaded from `host_key` (ed25519).
- **`recorder`** — `FileRecorder` asynchronously persists raw serial bytes to `serial_logs/<device>`, with size cap + header-trim when exceeded. Fed as a subscriber to the session.
- **`core`** — `PortManager` 管理 device → `SSHServer`（+ `FileRecorder`）；`Runtime` 串行协调不可变配置快照与串口/隧道的增量加载。`AutoStart` 启动配置串口；`RunDiscovery(ctx)` 按 `serial_discovery` 启动/周期枚举，按需映射未管理 COM，并在同一事务锁下尊重手动删除抑制。API 新增资源先校验、同步绑定串口 SSH 端口，失败回滚本批串口，再提交后台隧道启动。
- **`http`** — `Gateway` wires `net/http` routes (stdlib mux, no framework). `handlers.go` does routing by path-splitting under `/api/mappings/`; sub-paths `tail`, `log`, `write`, `exec` dispatch to dedicated handlers. `exec.go` implements SSE-style streaming command execution (subscribe → write → stream output until silence/timeout).
- **`adb`** — 原始 `host:version` 协议只读探测本机 5037；仅拒绝连接时启动可信绝对路径的 `adb.exe -L tcp:localhost:5037 server`，已有 server 不重启、不比较客户端版本。Windows 应用启动时为本机 named ADB 转发运行单次后台检查，失败仅 warning，停止时取消并等待启动器，不停止共享 server。顶层 `adb_server` 的 disabled/executable/startup_timeout 为启动期全局配置，变更需重启；LocalSystem 的设备授权密钥与用户账户可能不同，协议 ready 不代表设备 authorized。
- **`tunnel`** — `ReverseTunnel` opens an SSH reverse forward (`remote_port` → `target_host:local_port`) so a remote host can reach the gateway, ADB, or another LAN host. `target_host` defaults to `127.0.0.1`. In `mode: "ssh_proxy"`, the gateway terminates the inbound SSH connection with its own stable `host_key` and then dials the target as an SSH client, so remote known_hosts pins the gateway rather than the reflashing board. Three named instances can run: `reverse_tunnel` (gateway), `adb_reverse_tunnel` (ADB `5037`→`15037`), and `serial_ssh_tunnel` (all COM ports' SSH, forwards auto-derived from `ports`). For anything beyond those, use the `reverse_tunnels` list: an arbitrary number of extra tunnels, each a single forward by default, `kind: "serial_ssh"` to auto-derive per-COM-port forwards, or `kind: "local_forward"` (`LocalForward`, the SSH `-L` direction): listen on `bind_address:local_port` on this machine and forward each connection to `target_host:remote_port` dialed from the server side — used to reach server-only services (e.g. the opencli daemon on `19825`) from localhost without holding a manual SSH window. `tunnel.Manager` 统一管理三命名字段和列表条目，按名称幂等增量启动；`serial_ssh` 热增端口仅建立 delta 子连接，保持原连接运行。管理器启动路径默认不清理远端占用进程；显式 `remote_port_policy: reclaim_adb` 仅回收经精确 socket/非 root 同 UID/pidfd 验证的误启动 ADB server，要求 `remote_host_key_sha256` pin、loopback 单 TCP 转发到 5037、远端端口非 5037。远端 Linux/Python3/pidfd 不支持或归属不明时保留重试，不恢复旧通用清理。配置与边界见 README“ADB 转发端口被抢占时自动回收”。
- **`log`** — `slog` logger with lumberjack rotation; text/json format; stdout/file output.

### Data flow for a command
SSH client (or HTTP `/write`) → `SerialSession.writeCh` → serial port → read loop parses lines → `RingBuffer` + every `subscriber` channel → SSH handler / `/exec` SSE / `FileRecorder`.

## Config

`serial-gateway.yaml` is the live config. Key sections: `gateway.http_port`, `serial_defaults` (baudrate/timeout/`exec_silence_timeout`/`exec_max_duration`), `ssh.base_port` + `ssh.auth`, `ring_buffer`, `reconnect`, `reverse_tunnel` / `adb_reverse_tunnel`, `file_recording` (output dir, size/trim MB), `logging`, `ports` (list of `{device, baudrate}` to auto-start). `POST /api/reload` 的 JSON 请求增量加载资源，空请求体重读启动 YAML 的资源；不持久化，不删除/重建既有项。`PUT /api/config` 接受完整 JSON，只允许新增资源；全局参数变化需重启。`DELETE /api/tunnels/{name}` 停止指定逻辑隧道全部子连接并移除其内存配置，保留本地串口和启动 YAML；重读 YAML 可恢复。旧无名列表位置保留，避免其它隧道标识变化。`DELETE /api/mappings/{device}` 同步关闭该串口/录制器、移除内存端口配置，并局部撤销全部 `serial_ssh` 中对应监听；同连接其他串口不重连，空逻辑隧道保留，启动 YAML 不改。`serial_discovery` 默认关闭；启用后自动映射但不开物理 COM，拔出保留映射，DELETE 后本次运行抑制扫描重添，显式添加成功解除抑制；不写 YAML，全局发现设置变化需重启。`adb_server` 仅在 Windows 启动配置包含本机 named ADB 转发时默认执行单次检查，禁用/程序路径/超时变化需重启。契约与调用示例见 `README.md` 的“启动时自动启动本机 ADB server”“自动发现串口”和“热加载新串口和隧道”。

## Notes

- `.gitignore` excludes `*.exe`, `host_key*`, `gateway.log`, `serial_logs/`, `.claude/worktrees/`. The committed `host_key` is an exception (note `host_key` is tracked but `host_key*` is ignored — only the exact `host_key` file is kept).
- Windows-only features: COM port access. Tests assume a Windows host for real-port tests.
- The `run-serialgateway` and `serialgateway` skills (in `.claude/skills/`) build/start the server and drive the HTTP API — prefer them over manual `go build` + `curl` when iterating.
