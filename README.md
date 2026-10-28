# SerialGateway

将物理 COM 串口映射为 SSH 监听端口，并提供 HTTP REST API 进行管理和历史查询。

## 技术栈

| 组件 | 库 |
|---|---|
| 语言 | Go 1.22+ |
| SSH 服务 | [gliderlabs/ssh](https://github.com/gliderlabs/ssh) |
| 串口 | [go.bug.st/serial](https://github.com/bugst/go-serial) |
| 配置 | [gopkg.in/yaml.v3](https://gopkg.in/yaml.v3) |
| HTTP | `net/http`（标准库） |

## 用法

### 构建

```powershell
go build -o serial-gateway.exe ./cmd/serial-gateway/
```

### 配置

编辑 `serial-gateway.yaml`：

```yaml
gateway:
  http_port: 18080

serial_defaults:
  baudrate: 115200

ssh:
  base_port: 2200
  auth:
    type: "password"
    password: "serial"

ports:
  - device: "COM3"
    baudrate: 115200
```

`reverse_tunnel` 可选配置 `target_host`；默认转发到本机 `127.0.0.1`，也可以设成局域网内其它机器（例如 `192.168.1.10`），让远端通过反向隧道访问该主机的指定端口。若设置 `mode: "ssh_proxy"`，则由网关终止入站 SSH，并再以 SSH client 连接目标主机；远端看到的是网关自己的稳定 `host_key`，而不是目标主机的 host key。

### 自动发现串口

```yaml
serial_discovery:
  enabled: true          # 默认关闭，启用需重启服务
  scan_interval: 5s      # 默认每 5 秒扫描
  exclude: ["COM8"]     # 精确设备名，大小写不敏感；仅排除自动发现
```

- 启动后扫描一次，再按间隔枚举系统串口，为未管理的 COM 自动建立 SSH 映射、按录制配置创建录制器，并增量加入全部 `serial_ssh` 隧道；端口仍为 `ssh.base_port + COM 编号`，已有连接不重建。
- **自动映射不等于独占串口**：物理 COM 仍在首次 SSH session、HTTP 写入或执行时按需打开。扫描不会探测波特率、发送指令或抢占其他程序的串口；被占用时，实际打开操作会报错。
- 自动发现使用 `serial_defaults.baudrate`；`ports` 中显式配置的设备及波特率优先，排除列表也不禁用显式配置/API 添加的设备。仅自动接入规范的 `COM` 加正整数设备名（大小写不敏感、无前导零），不为其他设备路径另分配 SSH 端口。
- 每个设备独立添加；监听/录制器创建失败记录日志，下轮重试，不回滚其他已成功的设备。枚举失败时保留全部原映射。
- 拔出设备时保留映射，重新插入后仍可使用；已经打开过的会话沿用既有重连机制，尚未打开的设备仍按需打开。
- API 手动 DELETE 后，该设备在**本次运行期间**不再自动添加，拔插也不解除抑制。显式重新添加成功可恢复；删除远端转发失败时也暂停该设备自动添加，继续 DELETE 清理，不由扫描复活部分已删转发。
- 不写回 YAML。重启后重新扫描恢复当前可见设备，运行期删除抑制不跨重启；永久排除请维护 `exclude`，同时移除不再需要的显式 `ports` 项。
- `enabled`、`scan_interval`、`exclude` 是全局配置，`PUT /api/config` 不支持热改；空请求体 reload 仍仅加载资源，不改变自动发现设置。

### 启动

```powershell
.\serial-gateway.exe --config serial-gateway.yaml
```

### Windows 后台服务

程序支持原生 Windows SCM，无需 NSSM/WinSW。管理员 PowerShell 中注册（路径按实际部署修改）：

```powershell
$exe = 'C:\Users\yicong.wu\Documents\SerialGateway\serial-gateway.exe'
$cfg = 'C:\Users\yicong.wu\Documents\SerialGateway\serial-gateway.yaml'
New-Service -Name SerialGateway -BinaryPathName ('"' + $exe + '" --config "' + $cfg + '"') `
  -DisplayName SerialGateway -StartupType Automatic
sc.exe config SerialGateway start= delayed-auto
sc.exe failure SerialGateway reset= 86400 actions= restart/5000/restart/15000/restart/30000
Start-Service SerialGateway
Get-Service SerialGateway
```

服务模式以配置所在目录为工作目录，保留相对 `host_key`、日志和录制路径。默认服务账户是 `LocalSystem`，必须能读取配置中的 SSH 私钥；Session 0 不保证桌面 toast 可见。HTTP 实际绑定后才向 SCM 报告 Running；`Stop-Service` / 系统 Shutdown 直接取消后台任务并释放监听。

注册前先备份并停止旧 CLI 实例，避免端口冲突；服务安装后使用 `Start-Service`、`Stop-Service` 或 `Restart-Service` 管理，不再通过 `run.vbs` / 旧强杀脚本创建第二个实例。二进制升级需要先停服务，再替换，最后启动；配置不应被覆盖。

### SSH 连接设备

```powershell
ssh -p 2203 serial@localhost
```

端口映射规则：SSH 端口 = `base_port` + COM 端口号（如 COM3 → 2203，COM8 → 2208）。

### HTTP API

| 方法 | 端点 | 说明 |
|---|---|---|
| GET | `/api/ports` | 列出所有 COM 端口 |
| GET | `/api/mappings` | 列出当前映射 |
| POST | `/api/mappings` | 创建映射 `{"device": "COM3"}` |
| DELETE | `/api/mappings/{device}` | 删除映射 |
| GET | `/api/mappings/{device}/tail?lines=N` | 获取最近 N 行串口输出 |
| GET | `/api/mappings/{device}/log?format=text` | 获取完整串口历史 |
| POST | `/api/mappings/{device}/write` | 向串口发送指令 `{"data": "command\n"}` |
| GET | `/api/config` | 查看配置 |
| PUT | `/api/config` | 提交完整配置，增量启动新增资源；全局参数变化需重启 |
| POST | `/api/reload` | JSON 增量加载串口/隧道；空请求体重读启动 YAML 的资源列表 |
| GET | `/api/tunnels` | 查询已登记隧道及转发表（不返回认证信息） |
| DELETE | `/api/tunnels/{name}` | 停止并删除指定隧道，释放其端口，不修改 YAML |

### 热加载新串口和隧道（无需重启）

```powershell
$body = @{
  ports = @(@{ device = "COM8"; baudrate = 115200 })
  reverse_tunnels = @(@{
    name = "board-ssh"
    host = "10.80.38.24"
    port = 22
    user = "yicong.wu"
    private_key_file = "C:/Users/yicong.wu/.ssh/id_ed25519"
    remote_port = 10008
    target_host = "192.168.42.8"
    local_port = 22
    bind_address = "127.0.0.1"
  })
} | ConvertTo-Json -Depth 5

Invoke-RestMethod http://localhost:18080/api/reload `
  -Method POST -ContentType "application/json" -Body $body
Invoke-RestMethod http://localhost:18080/api/tunnels
```

也可以先往启动时指定的 YAML 中追加 `ports` / `reverse_tunnels`，再调用：

```powershell
Invoke-RestMethod http://localhost:18080/api/reload -Method POST
```

行为约定：

- **只追加，不删除或重建已有资源**。同名隧道/同设备相同配置重复加载不会重复启动；修改已有隧道或串口波特率返回 `400`。省略的旧资源保持运行。
- 新增列表隧道必须有唯一 `name`；支持 `kind: tcp`（默认）、`serial_ssh`、`local_forward`，以及 TCP 隧道的 `mode: ssh_proxy`。三个命名配置字段也可通过 JSON 加载。
- `202` 返回 `ports_added`、`tunnels_added` 和 `state: accepted`。串口 SSH 监听已绑定，但物理 COM 仍在首次 SSH/写入/执行时打开；隧道是后台连接，`accepted` **不等于远端已连通**。远端不可达时自动重试，应结合日志和远端端口探测确认连接。
- 新串口自动加入所有已登记的 `serial_ssh` 隧道；只为新增端口建立独立 SSH 子连接，已有串口会话和隧道不重连。空串口列表时也保留串口隧道配置，以便后续加载。
- 热加载的串口使用录制器；原 `POST /api/mappings` 仍为不自动录制的临时映射，但也会同步串口隧道。`DELETE /api/mappings/{device}` 停止本地映射/录制器、移除内存串口配置，并撤销所有 `serial_ssh` 中该串口的转发；不重启同隧道中的其他串口。
- 整批先校验；串口启动失败会回滚本批新建串口，旧资源不受影响。检测到配置内网关/串口/隧道端口冲突会拒绝；外部远端进程占用导致后台绑定失败并重试，**不会杀死远端端口占用进程**。配置的私钥路径须持续可读，重复加载也会校验密钥。
- JSON 请求只更新内存，**不写回 YAML**；要在重启后保留，请自行追加到启动配置。空请求体仅加载 YAML 中的资源，忽略全局设置变化，保留 CLI `--http-port` 覆盖。
- `PUT /api/config` 应以 `GET /api/config` 返回的完整 JSON 为基础，只追加资源；HTTP/SSH 基础端口、认证、串口默认值、录制/日志等全局字段变化返回 `400`，需要重启。JSON 的 `time.Duration` 字段沿用纳秒整数。
- API 未提供 HTTP 鉴权；热加载可读取网关机器的密钥路径并创建转发。仅允许可信管理客户端访问，不要将管理端口直接暴露到不可信网络。对 `local_forward` 建议显式设 `bind_address: 127.0.0.1`。

### 删除隧道（无需重启）

```powershell
$name = [Uri]::EscapeDataString('board-ssh')
Invoke-RestMethod ("http://localhost:18080/api/tunnels/" + $name) -Method DELETE
# 返回 {"name":"board-ssh","status":"removed"}
```

- 按 `/api/tunnels` 返回的 `name` 删除，三命名隧道和列表条目均支持；旧无名项使用 `reverse_tunnels[0]` 等位置名称，URL 中需转义。成功返回 `200`，不存在返回 `404`，服务正在关闭返回 `503`。
- 只关闭该逻辑隧道的全部 SSH 子连接与转发，包括 `serial_ssh` 的所有增量子连接；已有连接会断开，监听端口释放。**其他隧道和本地串口映射不停止**。
- 从内存配置中禁用该项，后续空 JSON `{}` 或无关资源 reload 不会自动复活。可通过 JSON 显式重新添加同名隧道，且可使用已释放的端口。
- **不修改启动 YAML**。如果 YAML 仍保留该项，空请求体重读 YAML 或服务重启后会恢复；需要永久删除时同时编辑 YAML。
- 删除网关管理 HTTP 的反向隧道时，经该隧道发起的请求会中途断开，可能收不到成功响应；删除后通过办公机本地 HTTP 或其他管理通道确认。操作前确认隧道名称，不删除当前唯一管理通道。

### 删除串口（无需重启）

```powershell
Invoke-RestMethod 'http://localhost:18080/api/mappings/COM8' -Method DELETE
# 返回 {"device":"COM8","status":"removed"}
```

- 停止该串口 SSH 和物理串口会话，排空并关闭录制器（历史日志保留），移除内存 `ports` 配置；撤销所有 `serial_ssh` 逻辑隧道中该串口的远端监听和活跃连接。
- 与它共享 SSH 子连接的其他串口保持可用。删除最后一个串口时仍保留空 `serial_ssh` 逻辑配置，以便以后新增串口自动转发。普通 TCP 隧道手工指向该端口时，不自动删除该独立隧道。
- 重复删除返回 `404`，停服中返回 `503`；删除后可以重新加载同设备/端口并设置新的波特率。空 JSON 或其他资源的 reload 不会自动复活已删除串口。
- 远端拒绝撤销或未在限定时间内应答时返回 `500`，不误报删除成功；可能已有部分转发撤销，`/api/tunnels` 显示 `remove_failed` 并保留失败端口预留。重新发 DELETE 可继续清理，在恢复前不通过普通 reload 复活部分已删转发。
- 不改 YAML。若 YAML 保留该设备，重读 YAML 或服务重启会恢复；永久删除需要同时编辑 YAML。

### 发送指令示例

```powershell
Invoke-RestMethod -Uri "http://localhost:18080/api/mappings/COM3/write" `
  -Method POST `
  -Body '{"data":"cat /etc/hostname\n"}' `
  -ContentType "application/json"
```

### 查看历史输出

```powershell
curl http://localhost:8080/api/mappings/COM3/tail?lines=50
```