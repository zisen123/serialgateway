# SerialGateway 集成测试环境 (tests/testbed)

本目录提供两个"真实 gateway 实例"（`srv-a` / `srv-b`）的脚手架，使用 PTY 模拟 COM 串口，不需要物理硬件。

## 目录结构

```
tests/testbed/
├── board.py          PTY 行协议板端模拟（help/status/uname/echo）
├── faultproxy.py     HTTP 故障注入代理（延迟/断流/500/畸形 SSE）
├── run.sh            主入口：构建、启动、冒烟、清理
├── Dockerfile        Linux 两阶段镜像（Go 编译 + python3 运行时）
├── compose.yaml      docker compose，srv-a/srv-b 双实例
└── .run/             所有临时产物（git 忽略）
    ├── bin/          本地模式编译的 serial-gateway
    ├── local/<inst>/ 本地实例 cwd：COM3 软链、config、host_key、logs
    └── docker/<inst> 容器模式 bind-mount cwd（同上结构）
```

## 端口分配

| 实例  | HTTP  | SSH base | COM3 SSH |
|-------|-------|----------|----------|
| srv-a | 19080 | 32100    | 32103    |
| srv-b | 19081 | 32200    | 32203    |

刻意避开线上 gateway 的 18080/2203。所有端口只绑 `127.0.0.1`：本地模式写在配置里，容器模式由 compose 的端口发布控制。

## 启动方式

```bash
# 自动选择（docker 可用则 docker，否则 local）
./tests/testbed/run.sh

# 强制本地模式（无 docker）
./tests/testbed/run.sh local

# 强制 docker 模式
./tests/testbed/run.sh docker

# 保留实例不停（方便手工测试）
./tests/testbed/run.sh local --keep
./tests/testbed/run.sh docker --keep

# 单独跑冒烟（已运行的实例）
./tests/testbed/run.sh smoke

# 停止所有实例（本地 PID + compose 两者都会清理）
./tests/testbed/run.sh down

# 停止并删除 .run/ 临时目录
./tests/testbed/run.sh down --clean
```

环境变量 `SG_BOARD_ARGS` 传入 board.py 行为参数，例如：

```bash
SG_BOARD_ARGS="--slow-ms 50 --noise --crlf" ./tests/testbed/run.sh local --keep
```

## board.py 行为参数

| 参数            | 说明                                      |
|-----------------|-------------------------------------------|
| `--slow-ms N`   | 每行响应前延迟 N ms                       |
| `--silent`      | 收命令不回应（测试超时 / silence_timeout） |
| `--noise`       | 响应前先发 ANSI 噪声行（测试解析容错）     |
| `--crlf`        | 行尾用 CRLF 而非 LF                        |
| `--banner`      | PTY 建立后立即发一行启动 banner            |
| `--verbose`     | 打印收到的原始字节到 stderr               |

行协议命令：`help`、`status`、`uname`、`echo <text>`

> `--silent` 会让 `run.sh` 的 exec 冒烟失败（预期行为），只适合单独验证 `silence_timeout` / 超时分支。

SSH 认证：用户名任意，密码 `testbed`（由 `run.sh` 生成的配置固定）。

## faultproxy.py 故障注入

代理运行在 gateway HTTP 前面，对特定路径注入故障：

```bash
# 对 /exec 返回 500
python3 tests/testbed/faultproxy.py \
    --listen 127.0.0.1:19180 --target 127.0.0.1:19080 \
    --status 500 --fail-path /exec

# 延迟 100ms 并在 64 字节后断流
python3 tests/testbed/faultproxy.py \
    --listen 127.0.0.1:19181 --target 127.0.0.1:19080 \
    --delay-ms 100 --drop-after 64

# 畸形 SSE 帧（截断 payload、合并 event、无效 UTF-8、缺 event: done）
python3 tests/testbed/faultproxy.py \
    --listen 127.0.0.1:19182 --target 127.0.0.1:19080 \
    --malformed-sse

# 随机 RST（概率 0.3）
python3 tests/testbed/faultproxy.py \
    --listen 127.0.0.1:19183 --target 127.0.0.1:19080 \
    --drop-prob 0.3
```

## 冒烟检查内容

每个实例各跑：

| 检查项                                | 说明                                 |
|---------------------------------------|--------------------------------------|
| `GET /api/ports`                      | 返回 `{"ports":[...]}`               |
| `GET /api/mappings`                   | COM3 存在，ssh_port=base+3           |
| `GET /api/mappings/COM3/exec?cmd=help\n` | SSE 有 `help - list ...` 且含 `event: done` |
| TCP connect SSH 端口                  | 32103 / 32203 可建立连接             |
| `serial_logs/COM3` 文件存在且非空     | 录制器正常写入                       |

## 已验证项

- 本地模式：双实例启动、PTY 软链（`COM3 -> /dev/pts/N`）、`serial.Open` 读写、全部冒烟（2026-12-11 通过）
- Docker 模式：镜像两阶段构建、容器 PTY 分配（`/dev/pts/0`）、bind-mount cwd、全部冒烟（2026-12-11 通过）
- `board.py` 行为参数：`--slow-ms`、`--silent`、`--noise`、`--crlf` 均已端到端验证
- `faultproxy.py`：`--status 500`（仅命中 `/exec`，其余路径透传）、`--malformed-sse`（无 `event: done`）、`--drop-after`（恰好在第 64 字节 RST，curl 56）、`--drop-prob`、`--delay-ms` 均已验证
- 精确 PID 清理：通过 `/proc/<pid>/cwd` 和 cmdline 双重校验，不误杀外部进程

## 未验证项与 fallback

- **SSH 全流程**：冒烟只做 TCP connect，未做 SSH 握手、密码认证和交互收发（宿主机无 `sshpass`）。
- **多 COM 口**（如 COM5）：脚手架只建了 COM3；要加就多起一个 board.py，在 cwd 下建对应软链，并把它写进生成的 `ports` 配置。
- **`/api/ports` 内容**：Linux 上枚举到的是宿主或容器里的 `/dev/tty*`，不会出现 `COM3`。冒烟只检查响应结构，客户端测试不能指望在里面找到 COM3。
- **Windows 专有行为**：Windows 服务、COM 枚举描述/HWID、ADB 自动启动（非 Windows 上直接跳过）都没覆盖。
- **基础镜像拉取**：本机直连 Docker Hub 超时（`Get "https://registry-1.docker.io/v2/": net/http: request canceled while waiting for connection (Client.Timeout exceeded while awaiting headers)`）。`run.sh` 会自动改用 `docker.m.daocloud.io/library/...`；也可以通过 `SG_TESTBED_GO_IMAGE` / `SG_TESTBED_RUNTIME_IMAGE` 指定内网镜像。

### Fallback：com0com / Windows VM

如果 PTY 软链方案失效（例如以后 `serial.Open` 改为校验 COM 名或只接受枚举到的端口），或者需要覆盖 Windows 专有行为：

1. 在 Windows VM 上安装 [com0com](https://sourceforge.net/projects/com0com/)，建一对虚拟串口，比如 `COM3 <-> COM203`（`setupc.exe install PortName=COM3 PortName=COM203`）。
2. gateway 照常映射 `COM3`；board 端用 pyserial 打开 `COM203`，跑同样的行协议。目前 board.py 只支持 PTY，要在 Windows 上用，得补一个 `--serial COM203` 参数。
3. 两台 VM（或同一台 VM 上用两份配置）分别使用 HTTP 19080/19081、SSH base 32100/32200，端口布局与本目录一致。

## 清理方式

```bash
./tests/testbed/run.sh down          # 停进程/容器
./tests/testbed/run.sh down --clean  # 停进程/容器 + 删除 .run/
```

`.run/` 在 `tests/testbed/.gitignore` 中被忽略，不进版本库。
