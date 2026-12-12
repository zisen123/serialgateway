# sgw 客户端 CLI 迁移方案

> 现状：用户级 skill `~/.claude/skills/serialgateway/SKILL.md`（25KB，204 行）承载大量 curl 配方、板端串口坑和 `serial_ssh.py` 用法。
> 目标：用仓库内的 Go CLI `cmd/sgw` 承担机械动作，skill 瘦身为判断层（目标 100–150 行），支持多 server 和设备别名。
> 对齐口径：已有行为以 `cmd/sgw/*.go` 为准；“本轮新增”是管理功能队友正在并行实现的约定，完成前不能当已上线功能。

---

## 一、现有内容处置清单

### 1.1 SKILL.md 各节

| 节标题 | 处置 | 理由 |
|---|---|---|
| 配置（API_BASE 设置） | **删除**，替换为 `sgw servers` 和配置说明 | CLI 管理 server 列表，不再手写 URL；运行实例是否升级仍须只读核验 |
| 资源管理与热加载（前三条规则） | **保留骨架**（3 行），指向 `api-management.md` | POST≠探测、只追加不重建、accepted≠connected 都是判断知识 |
| API 参考：列出串口 / 映射 | **删除** curl 配方 | `sgw ports` / `sgw mappings` 替代 |
| API 参考：exec | **删除** curl；**保留**缺尾 `%0A`、前导换行/空格、回显折行、PS2 续行、Ctrl+C 分型等坑 | CLI 只补尾换行和解析 SSE，不替 agent 判断板端状态 |
| API 参考：write | **删除** curl，更新 output 说明 | `sgw write` 默认不再打印服务端缓冲快照；需要时用 `--show-buffer`，不能把它当本次命令回显 |
| API 参考：tail / log | **删除** curl 配方 | `sgw tail` / `sgw log` 替代 |
| 交互模式（exec vs write vs ssh） | **保留**，压缩到 4–5 行 | 普通命令、原始写入、零等待捕获的选择无法自动化 |
| 注意事项 | **合并**进 exec 坑节，保留 3–4 条 | 尾换行、静默收尾、tail 默认 200 行；write 默认不补换行 |
| 历史日志 vs 实时状态 | **压缩**主体到 6 行，细节移入 `references/log-offset.md` | 保留时间戳、offset 取证、环覆盖等判断逻辑 |
| 启动目录的备份纪律 | **移入** `references/board-ops.md`（新建） | 板端运维知识，非网关 API |
| 长命令与传文件的坑 | **移入** `references/serial-transport.md`（新建） | 保留丢字符、PS2、base64、CRCRLF、telnet HTTP 等实测经验 |
| 零等待启动窗口与串口 SSH | **暂保留完整 Python 配方**，主 skill 增加 `sgw ssh` 基础入口 | 当前 `sgw ssh` 只是系统 ssh 包装器，尚不能替代持续捕获和 bootdelay=0 流程 |
| SSH 登录办公机（office-pc） | **缩到 2 行**，指向 `references/ssh-office-pwsh.md` | 主 skill 不重复已有 reference |
| 未映射串口的识别 | **移入** `references/discovery.md`（新建） | PnP、被动读和目标核验是低频判断流程 |
| References 索引 | **更新** | 增加上述新文件，修正管理 API 链接 |

### 1.2 references/ 文件

| 文件 | 处置 |
|---|---|
| `api-management.md` | **保留并纠偏**：补 `sgw reload`、`mapping add/rm`、`tunnel rm` 的语义；旧文中“DELETE 不撤本设备远端转发”等过期说法应统一，不只靠末尾纠正节维持两套口径 |
| `ssh-office-pwsh.md` | **保留** |
| `sse-image-recovery.md` | **保留** |
| `usb-download-recovery.md` | **保留** |
| `office-z-drive.md` | **保留** |
| `wt-remote-lag-diagnosis.md` | **保留** |
| _(新)_ `serial-transport.md` | 承接长命令、PS2、base64、CRCRLF、telnet HTTP 坑 |
| _(新)_ `board-ops.md` | 承接启动目录备份、`rc*` glob 规则 |
| _(新)_ `discovery.md` | 承接未映射串口识别 |
| _(新)_ `log-offset.md` | 承接 offset 取证、环覆盖交集、末行无换行坑；ring buffer 上限以现场配置为准，不写死 |

### 1.3 scripts/

| 文件 | 处置 |
|---|---|
| `serial_ssh.py` | **暂保留原位**，能力已全部迁入 `sgw ssh`（含 `--send-spaces`、`--ready-marker`），待真实板 bootdelay=0 回归通过后删除，Python helper 签名移入 `references/ssh-office-pwsh.md` 末节 |
| `office-run.sh` | **保留**，主 skill 留 2 行指针；`sgw` 不封装 office 侧操作 |

---

## 二、sgw 命令与接口

### 2.1 配置与目标寻址

默认配置文件是 `~/.config/sgw/config.yaml`；Windows 优先为 `%APPDATA%\sgw\config.yaml`。`--config PATH` 完全替换默认及环境配置；未给 `--config` 时，先读存在的默认文件，再用 `SGW_CONFIG` 指定文件覆盖合并。`SGW_SERVER` **未实现**，不能写入用法。

```yaml
servers:
  - name: local
    url: http://127.0.0.1:18080
    default: true
  - name: office
    url: http://10.80.38.24:18080
aliases:
  board1: office/COM25
  board2:
    server: office
    device: COM44
```

- `servers` 是 `{name,url,default}` 列表，不是 map；只能有一个 `default: true`。URL 可省略 `http://`，仅支持 HTTP/HTTPS。
- 合并时 server 按 `name` 覆盖、alias 按名称覆盖；新 server 追加。配置里的 alias 不得与 server 同名，必须指向已配置 server。
- 目标可写 `server/device`、`aliases` 中的短名或裸 device。裸 device 的 server 选择顺序：`--server` → 唯一 server → default；多台且无 default 时退出 2，不猜第一台。
- `ports`、`mappings` 的位置参数可省略，也可写 server、alias 或 `server/device`（后两者只取 server 侧）；也可用 `--server`。目标与 `--server` / `--device` 指向冲突时退出 2。
- `exec` 支持重复 `--target server/device` 或重复 `--device DEVICE`，两者不能混用；其他命令至多一个 `--device`。命令参数中含 `-` 时放到 `--` 后，避免被当作本地 flag。

### 2.2 命令清单

| 命令 | 服务端操作 | 行为与参数 |
|---|---|---|
| `sgw servers` | — | 列出配置的 name、URL、default，不访问网络 |
| `sgw ports [SERVER]` | `GET /api/ports` | 列端口及 SSH 端口、状态、波特率、描述 |
| `sgw mappings [SERVER]` | `GET /api/mappings` | 列 serial_port、ssh_port、connected、status 等 |
| `sgw exec TARGET... [--] CMD...` | `GET /api/mappings/{device}/exec` | 自动补一个尾 `\n`，流式打印串口行；支持 `--silence-timeout 秒`、`--max-duration 秒` |
| `sgw write TARGET DATA...` | `POST /api/mappings/{device}/write` | **本轮新增语义**：默认原样发送，不补换行；`--escapes` 解析 `\n \r \t \\ \xHH`，`--newline` 末尾补 `\n` |
| `sgw tail TARGET [--lines N]` | `GET /api/mappings/{device}/tail?lines=N` | 默认 200 行，输出正文 |
| `sgw log TARGET` | `GET /api/mappings/{device}/log?format=text` | 输出当前 RingBuffer 的 `content`；无 CLI `--format` 参数 |
| `sgw ssh TARGET [--user USER] [-- SSH参数...]` | 先 `GET /api/mappings`，再执行系统 `ssh` | 使用响应中匹配设备的 `ssh_port`，不按 base+COM 自行计算；主机名取 server URL |
| `sgw reload [--server S] [--file PATH\|-] [--data JSON]` | `POST /api/reload` | **本轮新增**；无输入发空请求体重读启动 YAML；`--data '{}'` 是不读 YAML 的空增量，二者不同 |
| `sgw mapping add TARGET [--baudrate N] [--temporary]` | 默认 `POST /api/reload`；临时模式 `POST /api/mappings` | **本轮新增**；默认配置热加载并带录制器，`--temporary` 为不录制的临时映射 |
| `sgw mapping rm TARGET --yes` | `DELETE /api/mappings/{device}` | **本轮新增**；停止串口/录制器并撤本设备的 serial_ssh 转发，不改启动 YAML |
| `sgw tunnels [--server S]` | `GET /api/tunnels` | **本轮新增**；列登记隧道及 forwards，不含认证字段 |
| `sgw tunnel rm NAME [--server S] --yes` | `DELETE /api/tunnels/{name}` | **本轮新增**；停止该逻辑隧道全部子连接，不改 YAML |

旧方案中的 `add-mapping`、`del-mapping`、`del-tunnel` 不再使用。所有 reload、新增、删除命令只作用于单台 server，不像多目标 `exec` 那样扇出；不做交互式确认，缺 `--yes` 直接退出 2 并说明后果，避免 agent 卡在等待输入。

通用参数：`--config PATH`、`--json`、`--server NAME`、`--device DEVICE`、`--timeout 秒`、`-h/--help`。普通 HTTP 超时默认 30 秒；`exec` 不使用这个总超时，流式请求由服务端静默/最长时长及客户端 `--max-duration + 30s` 的兜底控制。

### 2.3 write 与 exec 输出语义

`write` 默认只打印“已写入 N 字节 → 目标”。加 `--show-buffer` 才打印服务端快照，并在 stderr 说明它是写入约 500ms 后缓冲区最近 50 行，可能混入历史，不是本条命令的可靠回显。JSON data 为 `{sent,bytes}`；带 `--show-buffer` 时增加 `buffer_snapshot`。

`exec` 按 SSE 事件边界解析，不按内容过滤：只把非 `done` 事件的 `data:` 行作为设备输出，`event: done` 的 `{"reason":...}` 单独作为收尾原因。单目标文本模式把收尾写到 stderr，stdout 只含设备行；单目标 JSON 收完流后输出 `data:{lines,reason}`，不是原始 SSE。缺 `done` 而 EOF 时 reason 为 `eof`，当前仍可能退出 0，必须检查收尾原因。多目标并发执行，JSON 和文本都输出 NDJSON 结果；部分失败退出 4，全部失败返回首个失败码。

`log` 是独立历史查询，不过滤任何行；它不会包含同一次 exec 的 SSE `done` 事件，除非该文本本身由设备输出。

### 2.4 JSON 与退出码

`--json` 统一输出信封 `{ok,server,device,target,data,error}`；失败时 `ok` 缺省为 false，错误为 `{code,kind,message,hint}`。多目标 exec 每目标一行。不要把它描述成“API 原始 JSON”。

| 退出码 | 含义 |
|---|---|
| 0 | 成功 |
| 1 | 远端或业务失败；**所有 HTTP 4xx/5xx（含 404、500）都归这里**，也含响应解析失败 |
| 2 | 用法或配置错误，包括多 server 无法确定目标、未知参数、缺 `--yes` |
| 3 | 连接失败、请求超时、SSH 退出 255 或无法启动系统 ssh |
| 4 | 多目标 exec 仅部分失败 |

`sgw ssh` 下系统 ssh 非 255 的退出码归为 1，成功为 0；当前没有专用 130 中断映射。`exec` 的 `reason=silence/timeout` 只表示网关收尾，不证明板端命令成功。

---

## 三、改造后 SKILL.md 目录结构

目标 100–150 行，以下为目录骨架：

```text
# SerialGateway
## 概览
  - sgw 是机械动作入口，skill 负责判断
  - 只读能力检查：GET /api/tunnels 200、GET /api/reload 405
  - 默认 URL/源码版本不代表线上实例已升级
## 目标寻址
  - config.yaml、servers 列表、aliases
  - --server / 唯一 server / default；无 SGW_SERVER
## 命令速查
  - command → 用途 → API；--json；退出码
## 何时用哪个通道
  - exec：普通命令，自带发送、流式回传和完成信号
  - write：原始字节；默认不补换行、不打印混合历史快照
  - ssh：基础交互用 sgw ssh；bootdelay=0/原始捕获暂用 serial_ssh.py
  - tail/log：只读历史，不触发发送
## exec 执行坑（板端协议层）
  - CLI 自动补尾换行；直接 HTTP 仍手写 %0A
  - 前导 %0A 清残留；U-Boot 前导空格并验回显
  - 回显、提示符、total/__DONE_ 等仍须按任务解析
  - 回显约 64 字符折行；用 TAG=value 或拆短命令
  - PS2 续行发 '+换行；cat * 占 stdin 才用 Ctrl+C
  - 重启后 shell 未起，marker miss 允许重试，不直接判故障
## 历史日志与实时状态
  - /log 是 RingBuffer，/tail 是尾部文本；必须看时间戳
  - offset 取证与环覆盖细节见 log-offset.md
## 管理操作
  - mapping add/rm、reload、tunnel rm；删除须显式 --yes
  - 变更只打单台 server；reload 只追加，空 body 不等于 {}
  - DELETE 改内存不改 YAML；操作前核目标与版本
## References 索引
  - api-management / serial-transport / board-ops / discovery / log-offset
  - ssh-office-pwsh / sse-image-recovery / usb-download-recovery
  - office-z-drive / wt-remote-lag-diagnosis
```

---

## 四、agent 验收场景

### S1 多 server 明确寻址
配置 `local`、`office` 且无 default，执行 `sgw ports`。预期退出 2，提示用 `server/device`、`--server` 或 default；不选第一台。可用本地单元测试或 testbed 双实例配置验证。

### S2 device alias 展开
配置 `aliases: {board1: office/COM25}`，执行 `sgw exec board1 "uname -a"`。预期请求 office 的 COM25。testbed 默认只有 COM3，可将 alias 指向 `srv-a/COM3`；COM25 示例需真实板或另建 PTY。

### S3 离线 server
执行 `sgw --server office mappings`，office 不可达。预期退出 3、stderr 报连接/超时错误；不输出空列表，JSON 模式也不输出伪成功的空 mappings。无需真实板。

### S4 HTTP 错误与板端解析分开处理
`COM99` 返回 404 和 serial open 失败返回 500 时都退出 1，错误文本保留 HTTP 状态和远端 error；不能用退出码区分二者。回显折行场景沿用原 S6：agent 不按完整原命令整行过滤，使用 `TAG=value` 或拆短命令。HTTP 500 可用 testbed `faultproxy.py`；真实 serial open 失败需相应设备环境。

### S5 exec 缺尾换行自动补全
执行 `sgw exec COM25 "uname -a"`。预期 CLI 在 cmd 末尾补 `\n`，已有尾换行则不重复添加；直接调用 HTTP 仍需 `%0A`。可用 testbed 的 COM3 验证。

### S6 多目标部分失败
同一 server 对一个有效、一个失败 device 执行 `sgw exec --device COM3 --device COM9 ...`。预期逐目标输出结果，部分成功退出 4，全部失败返回首个错误码。可在 testbed 配合同名 device 与故障代理构造，或运行现有集成测试。

### S7 exec 收尾与 log 历史不混淆
执行 `sgw exec COM3 ...`：stdout 不含 done 事件的 `{"reason":"silence"}`，原因在 stderr/JSON 的 reason；`sgw log COM3 | wc -l` 只统计 RingBuffer 内容，CLI 不做 reason 过滤，也不会自动包含 exec 的 SSE done 事件。可用 testbed 验证；板端实际行数核对仍需真实输出。

### S8 PS2 续行恢复
长命令丢引号后出现 `> `，执行 `sgw write --escapes COM25 "'\n"`，发送单引号加换行闭合引号；不发 Ctrl+C、不重启。这是本轮 write 新语义，需真实 busybox 场景复现，不由 testbed 行协议板模拟保证。

### S9 删除操作非交互门禁
执行 `sgw mapping rm COM25` 或 `sgw tunnel rm NAME`，不带 `--yes`。预期立即退出 2，说明将停止的资源和 YAML 保留边界，不等待输入、不发请求；人工/agent 明确决策后加 `--yes` 才执行。属于本轮新增，可用 testbed 做无真实硬件的删除验证。

### S10 多 server 下 ssh 寻址
执行 `sgw ssh --server office board1 -- version`。预期先读 office mappings，取 board1 对应设备的实际 `ssh_port`，连接 server URL 的主机名并透传 `version`；不读取配置里的 base_port，也没有 `--expect` 匹配和按 expectation 给退出码的行为。系统 ssh 可用 testbed（密码 `testbed`）；testbed README 当前仅记录 TCP connect 已验证，完整认证/交互仍需补验。

### S11 reload accepted 不等于 connected
执行 `sgw reload --file additions.json`，server 返回 202。预期成功时展示 ports_added/tunnels_added，并提示 accepted 不等于远端已连通；再用 `sgw tunnels` 查 state，并结合日志和实际转发核验。空参数 reload 与 `--data '{}'` 分别验“读启动 YAML”和“空增量”。本轮新增；testbed 可验 HTTP 语义，真实远端隧道需相应 SSH 服务。

### S12 Ctrl+C 场景识别
`cat *` 在空目录占住前台 stdin、提示符仍为 `# ` 时，执行 `sgw write --escapes COM25 "\x03"` 发送 0x03；不发 `'`+回车、不重启。与 S8 的 PS2 续行分型保留。需真实 busybox 板验证，testbed 的 board.py 不模拟该行为。

---

## 五、迁移决策、风险与实现状态

### D1 实现语言与 ssh 边界（已决定）
CLI 用 Go，位于 `cmd/sgw`。当前 `cmdSSH` 通过 `os/exec` 调 PATH 中的系统 `ssh`，不是 Go SSH 库，也不调用 `serial_ssh.py`；端口来自 `/api/mappings`，host 来自 server URL，`--user` 和 `--` 后参数透传。系统 ssh 的 known_hosts/信任策略保持其自身行为。

`serial_ssh.py` 的第一阶段能力已移植到 `sgw ssh`：`--expect`、`--duration`、`--log`（原始字节、拒绝覆盖）、`--known-hosts`、`--expected-host-key`（pin 优先）、`--password-env`。第二阶段已移植 `--send-spaces`（每 3ms 发 32 个空格，不读本地 stdin，未给时长/expect 时默认 10 秒）和 `--ready-marker[=文本]`（shell 建立后、任何串口输出前向 stderr 打印，默认 READY）。真实板 bootdelay=0 回归通过前，截停仍以 `serial_ssh.py` 为准。

### D2 配置位置（已决定）
采用第 2.1 节的 `config.yaml`、servers 列表和 aliases 映射，不放 skill 目录，不支持旧的 `servers.yaml`/`devices:` 结构，也不支持 `SGW_SERVER`。`--config` 与 `SGW_CONFIG` 的覆盖/合并按 `config.go` 执行。

### D3 Windows 构建与分发（已决定）
采用 skill 目录自包含：Linux 与 Windows 二进制分别放在 `~/.claude/skills/serialgateway/bin/sgw` 和 `bin/sgw.exe`，skill 内用相对/绝对路径调用，不依赖 PATH。升级方式为重新构建并覆盖这两个文件；仓库仍是唯一源码，skill 目录只放产物。办公机尚未实际部署验证，不能把“已放入 skill 目录”写成“办公机已可用”。

### D4 serial_ssh.py 归属（待决）
当前保留在 skill，仓库没有其副本，Go CLI 也不依赖它。高级 SSH 能力若迁入 Go，再决定删除 Python 或保留作兼容工具；迁入仓库 vendor 的旧提议不再视为既定方案。

### D5 分步迁移（基本完成）
CLI 基础命令、管理命令与 `sgw ssh` 第一阶段（expect/duration/log/known_hosts/pin）均已实现并验收；主 skill 已从 203 行瘦身到 133 行，curl 配方删除，长内容移入 `references/serial-transport.md`、`board-ops.md`、`discovery.md`、`log-offset.md`。`--send-spaces`、`--ready-marker` 已在 Go 中实现，但未经真实板回归，零等待截停暂仍用 `scripts/serial_ssh.py`。

### D6 exec 尾换行（已决定）
`exec` 已实现自动补尾换行，已有 `\n` 不重复补。直接 HTTP API 仍须手写 `%0A`；老脚本若继续直调 API，不经过 CLI，不存在 CLI 双补问题。`write` 则保持原样，必须显式 `--newline` 或 `--escapes` 才产生换行。

### R1 上线前仍需核验
- 线上旧 gateway 的 SSE/管理 API 能力用只读请求确认；源码和测试通过不能证明实际入口已升级。旧 tail JSON 仅按现场响应兼容，不主动猜格式。
- `--send-spaces` 每批 32 字节、3ms 间隔的 bootdelay 窗口可靠性要按真实板回归；系统 ssh 包装器目前没有此能力。
- 当前 exec 对无 done 的 EOF 可返回成功，agent 必须检查 reason；是否要改成失败属于后续行为决策，本方案不擅自改代码。

## 六、实现状态

- **已实现并验收**：Go CLI、配置加载/合并、server/device/alias 寻址；servers、ports、mappings、exec、write、tail、log、系统 ssh 包装；exec 尾换行、SSE 解析、多目标及退出码/JSON 信封；write 的 `--escapes` / `--newline` / `--show-buffer` 与简化默认输出；reload；mapping add/rm；tunnels；tunnel rm；删除命令的非交互 `--yes` 门禁及单 server 约束；Windows 交叉编译；PTY 双 gateway testbed；管理命令与 write 的 httptest 单测。
- **已落地**：主 skill 瘦身到 133 行（原 203 行），新增 `references/serial-transport.md`、`board-ops.md`、`discovery.md`、`log-offset.md`；Linux/Windows 二进制放在 skill 的 `bin/` 下，自包含调用。
- **sgw ssh 第一阶段**：`--expect`（跨块匹配，仅给 expect 时默认 30 秒上限）、`--duration`、`--log`（原始字节、拒绝覆盖）、`--known-hosts`、`--expected-host-key`（优先于 known_hosts）、`--password-env`；stdin EOF 后按 1.5 秒输出静默收尾，避免网关不关通道导致挂起。已在 PTY 双实例上验证握手、指纹拒绝、日志保真、expect 命中与超时。
- **sgw ssh 第二阶段**：`--send-spaces` 与 `--ready-marker`。与 Python 版不同，`--ready-marker` 不带值时用 READY，自定义须写 `--ready-marker=文本`，避免吞掉后面的位置参数；发送失败按连接错误 rc 3。已在内存 SSH 服务器上验证空格到达、READY 先于输出且 stdin 未被读取，在 PTY 实例上验证 10 秒默认窗口、expect 超时 rc 1、发送后 exec 仍正常。
- **待做**：真实板 bootdelay=0 回归（需授权复位）后让 skill 改用 `sgw ssh` 并删除 `serial_ssh.py`；办公机 Windows 二进制只在只读命令上验证过，exec/write 未对真实板验收；旧 skill 配方在下游会话中的残留清理。
