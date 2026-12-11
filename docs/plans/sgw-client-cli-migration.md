# sgw 客户端 CLI 迁移方案

> 现状：用户级 skill `~/.claude/skills/serialgateway/SKILL.md`（25KB，204 行）承载大量 curl 配方、板端串口坑和 `serial_ssh.py` 用法。
> 目标：引入 `sgw` CLI 承担所有机械动作，skill 瘦身为判断层（100-150 行），支持多 server alias。

---

## 一、现有内容处置清单

### 1.1 SKILL.md 各节

| 节标题 | 处置 | 理由 |
|---|---|---|
| 配置（API_BASE 设置） | **删除**，替换为 `sgw servers` 命令 | CLI 管理 server 列表，不再手写 URL |
| 资源管理与热加载（前三条规则） | **保留骨架**（3 行），指向 api-management.md | 判断层：POST≠探测、只追加不重建；机械动作交 CLI |
| API 参考：列出串口 | **删除**（curl 配方） | `sgw ports` 替代 |
| API 参考：列出映射 | **删除**（curl 配方） | `sgw mappings` 替代 |
| API 参考：exec（curl 配方部分） | **删除** curl；**保留**所有坑（缺尾 `%0A`、回显折行、reason 行、PS2 续行、Ctrl+C 分型） | 坑是判断知识，CLI 只处理编码，不处理串口协议坑 |
| API 参考：write（curl 配方） | **删除**，保留"500ms 自带采样、output 自带回显"注意 | `sgw write` 替代 |
| API 参考：tail / log（curl 配方） | **删除** | `sgw tail` / `sgw log` 替代 |
| 交互模式（exec vs write vs ssh 选择） | **保留**，压缩到 4-5 行 | 纯判断，无法自动化 |
| 注意事项（`\n` 要求、silence_timeout、tail 默认 200 行） | **合并**进 exec 坑节，保留 3-4 条 | 减少重复 |
| 历史日志 vs 实时状态（offset 取证、ring buffer 逻辑） | **压缩**主体到 6 行，细节移入 `references/log-offset.md` | 判断逻辑保留，操作流程移出 |
| 启动目录的备份纪律 | **移入** `references/board-ops.md`（新建） | 板端运维知识，非网关 API |
| 长命令与传文件的坑 | **移入** `references/serial-transport.md`（新建） | 超长，纯板端经验 |
| 零等待启动窗口与串口 SSH | **保留骨架**（约 10 行）：`sgw ssh` 命令形式 + 坑（首字母丢失、U-Boot 前导空格） | bootdelay=0 是判断知识 |
| SSH 登录办公机（office-pc） | **缩到 2 行**，指向 `references/ssh-office-pwsh.md` | 现已在 references，主 skill 不重复 |
| 未映射串口的识别 | **移入** `references/discovery.md`（新建） | 低频操作，非日常路径 |
| References 索引 | **更新** | 新增三个文件，更新 api-management.md 链接 |

### 1.2 references/ 文件

| 文件 | 处置 |
|---|---|
| `api-management.md` | **保留**，补充 `sgw reload` 对应的 JSON 语义说明（入参 / 响应字段）；已有纠正节不动 |
| `ssh-office-pwsh.md` | **保留**，主 skill 只留 2 行指针 |
| `sse-image-recovery.md` | **保留** |
| `usb-download-recovery.md` | **保留** |
| `office-z-drive.md` | **保留** |
| `wt-remote-lag-diagnosis.md` | **保留** |
| _(新)_ `serial-transport.md` | 承接：长命令丢字符、PS2 续行恢复、base64 传文件、CRCRLF、telnet HTTP 坑 |
| _(新)_ `board-ops.md` | 承接：启动目录备份纪律、`rc*` glob 通配规则 |
| _(新)_ `discovery.md` | 承接：未映射串口识别（PnP、被动读、目标核验流程） |
| _(新)_ `log-offset.md` | 承接：offset 取证、ring buffer 环覆盖交集算法、末行无换行坑 |

### 1.3 scripts/

| 文件 | 处置 |
|---|---|
| `serial_ssh.py` | **保留原文件**作为 `sgw ssh` 的后端；CLI 对 agent 暴露简化参数，内部调用或复用 `open_client()` 逻辑；Python helper 签名（`open_client`, `capture`）移入 `references/ssh-office-pwsh.md` 末节 |
| `office-run.sh` | **保留**，主 skill 通过 2 行指针引用；`sgw` 暂不封装 office 侧操作 |

---

## 二、sgw 命令表

### 2.1 命令清单

| 命令 | HTTP 操作 | 说明 |
|---|---|---|
| `sgw servers` | — | 列出已配置的 server alias 及 URL |
| `sgw ports` | `GET /api/ports` | 列出 COM 端口及 ssh_port、status |
| `sgw mappings` | `GET /api/mappings` | 列出当前映射（serial_port, ssh_port, baudrate, connected, status） |
| `sgw exec DEVICE CMD` | `GET /api/mappings/{device}/exec` | 发送命令并流式输出；自动补尾换行；过滤 `{"reason":...}` 收尾行 |
| `sgw write DEVICE DATA` | `POST /api/mappings/{device}/write` | 发送数据，打印 `output` 字段 |
| `sgw tail DEVICE` | `GET /api/mappings/{device}/tail` | 读最近 N 行，`--lines N` 指定（默认 200） |
| `sgw log DEVICE` | `GET /api/mappings/{device}/log` | 读 RingBuffer 全量历史，`--format text|jsonl`，打印 `content` |
| `sgw ssh DEVICE [CMD]` | SSH port（base+COM 号） | 持久 SSH 通道；`--send-spaces`、`--duration`、`--expect REGEX`、`--log FILE`、`--ready-marker`、`--known-hosts`、`--fingerprint` 对应 `serial_ssh.py` |
| `sgw reload` | `POST /api/reload` | `--file JSON文件` 或 `--json '{...}'` 增量加载；无参数读启动 YAML |
| `sgw add-mapping DEVICE` | `POST /api/mappings` | 创建临时映射（不带录制器）；`--reload` 改用 reload 路径（带录制器） |
| `sgw del-mapping DEVICE` | `DELETE /api/mappings/{device}` | 确认后删除；`--yes` 跳过确认 |
| `sgw tunnels` | `GET /api/tunnels` | 列出隧道及 forwards（不含认证字段） |
| `sgw del-tunnel NAME` | `DELETE /api/tunnels/{name}` | 确认后删除；`--yes` 跳过确认 |

### 2.2 通用 flag

```
--server ALIAS|URL   目标 server；缺省时用 SGW_SERVER 环境变量或配置文件 default
--json               以 API 原始 JSON 输出（所有命令均支持）
--timeout SEC        连接超时，默认 5s
```

### 2.3 目标寻址规则

server 配置文件（建议 `~/.config/sgw/servers.yaml`，或仓库同级文件）：

```yaml
default: local
servers:
  local:  http://127.0.0.1:18080
  office: http://10.80.38.24:18080     # 经反向隧道
  board1: http://127.0.0.1:18080       # alias 重名时以 --server 明确
```

寻址优先级：`--server` > `SGW_SERVER` env > 配置文件 `default` 字段。
多 server 且无 default 时，`sgw ports` 报错要求显式指定（不猜测）。

**device 寻址**：`sgw exec COM25 CMD` 等价于 `sgw exec --device COM25 CMD`；
允许 device alias，如 `board1=COM25`，在 servers.yaml 的 devices 节下定义。

### 2.4 --json 解析约定

- `sgw ports --json` → `{"ports":[{device, description, hwid, baudrate, ssh_port, status}]}`
- `sgw mappings --json` → `{"mappings":[{serial_port, ssh_port, baudrate, connected, status, connections}]}`
- `sgw exec --json …` → 原始 SSE 流，不过滤，agent 自行处理 `event: done` 和 `{"reason":...}`
- `sgw reload --json` → `{ports_added, tunnels_added, state}`
- `sgw tunnels --json` → `{"tunnels":[{name, kind, host, port, bind_address, local_port, remote_port_policy, state, forwards}]}`

### 2.5 退出码

| 值 | 含义 |
|---|---|
| 0 | 成功（`sgw ssh` 表示 expect 匹配或无 expectation 正常到时） |
| 1 | 语义失败（`sgw ssh` expect 超时；mapping not found） |
| 2 | 连接/传输错误（连接超时、SSH 握手失败、通道关闭） |
| 3 | 服务端错误（HTTP 5xx） |
| 4 | 输入/校验错误（HTTP 4xx；参数不合法） |
| 130 | 中断（SIGINT） |

---

## 三、改造后 SKILL.md 目录结构

目标 100-150 行，以下是**目录骨架**（`#` 标注行数估算）：

```
# SerialGateway                                             (~2行)

## 概览                                                      (~4行)
  - sgw CLI 是机械动作入口；skill 负责判断
  - 能力检查方式（GET /api/tunnels 判断 vs GET /api/reload 405）
  - 本服务器默认 http://127.0.0.1:18080，不代表已升级

## 目标寻址                                                  (~8行)
  - server alias 配置位置
  - --server / SGW_SERVER / default 优先级
  - device alias
  - 多 server 无 default 时报错，不猜

## 命令速查                                                  (~25行)
  - 表格：command → 用途 → 对应 API
  - --json flag
  - 退出码表

## 何时用哪个通道                                            (~8行)
  - exec：普通命令，自带发送+流式回传+完成信号
  - write：fire-and-forget，output 自带 500ms 采样（50行窗口，≥4KB 截断）
  - ssh：bootdelay=0 截停、持久原始捕获
  - tail/log：历史查询，不触发发送

## exec 执行坑（板端协议层）                                (~30行)
  - 尾换行：CLI 自动补，直接传 API 仍需 %0A
  - 前导 %0A 清残留；U-Boot 前导空格并验回显
  - reason 行过滤规则（同时排除 total/__DONE_/[root@/{"reason"）
  - 回显折行（约 64 字符）：用 TAG=value 或命令拆短，不按整行匹配
  - PS2 续行（>）恢复：发 ' + \n，区别于 Ctrl+C
  - Ctrl+C（0x03）场景：cat * 占 stdin 时有效，PS2 续行时无效
  - 重启后 shell 未起，marker miss 只判重试，不判故障

## 历史日志与实时状态                                       (~10行)
  - /log 返回 RingBuffer，/tail 返回尾部文本
  - 时间戳必看，不直接当当前状态
  - offset 取证三步：记基线→动作→只读新增（细节见 log-offset.md）
  - ring buffer 最大 100000 行 / 10MB

## 管理操作                                                 (~10行)
  - add/del-mapping、reload、del-tunnel 须确认（--yes 跳过）
  - reload 只追加不重建，{} 不等于无 body
  - DELETE 移除内存配置，不改 YAML
  - 危险操作前核 API_BASE 与版本

## References 索引                                          (~12行)
  - api-management.md
  - serial-transport.md
  - board-ops.md
  - discovery.md
  - log-offset.md
  - ssh-office-pwsh.md
  - sse-image-recovery.md
  - usb-download-recovery.md
  - office-z-drive.md
  - wt-remote-lag-diagnosis.md
```

估算：约 110-125 行。

---

## 四、agent 验收场景

### S1 多 server 明确寻址
输入：配置了 `local` 和 `office` 两个 server，无 default。
操作：`sgw ports`。
预期：rc=4，错误提示"未配置默认 server，请指定 --server"，不静默选第一个。

### S2 device alias 展开
输入：`devices: { board1: COM25 }` 在 servers.yaml。
操作：`sgw exec board1 "uname -a"`。
预期：CLI 展开为 `GET /api/mappings/COM25/exec?cmd=...`，不报 mapping not found。

### S3 离线 server
输入：`sgw --server office mappings`，office server 不可达。
预期：rc=2，提示连接超时，不输出空映射列表，不输出 `{"mappings":[]}`。

### S4 HTTP 错误码区分
场景 A：`sgw exec COM99 "ls"` → server 返回 404（mapping not found）→ rc=1。
场景 B：`sgw exec COM25 "ls"` → server 返回 500（serial open failed）→ rc=3。
agent 应区分两者，前者报设备不存在，后者报服务端故障，不混淆。

### S5 缺尾换行自动补全
输入：`sgw exec COM25 "uname -a"`（用户未写 `\n`）。
预期：CLI 在拼 URL 时自动在 cmd 末尾补 `\n`，等价于 `cmd=uname%20-a%0A`；输出包含完整 uname 回显。

### S6 回显折行不误过滤
场景：命令 `awk '{print $22}' /proc/net/dev` 经 exec 发出，回显被折为两行 `awk '{pri` / `nt $22}' /proc/net/dev`。
预期：agent 过滤回显时不要求整行匹配原始命令字符串，只按 `TAG=value` 格式或提示符行判断命令完成。

### S7 reason 行不计入输出
场景：`sgw log COM25 | wc -l` 统计行数。
预期：`{"reason":"silence"}` 收尾行已被 CLI 过滤，`wc -l` 结果与板端实际行数一致；不多算 1 行。

### S8 PS2 续行恢复
场景：exec 返回流中出现 `> ` 提示符行而非 `# `，说明长命令丢引号进入 PS2 续行。
预期：agent 识别后发送 `'` + `\n`（通过 `sgw write COM25 "'\n"`）闭合引号，不发 Ctrl+C（0x03），不重启。

### S9 危险操作确认
场景：agent 执行 `sgw del-mapping COM25`。
预期：CLI 打印"即将删除 COM25 映射，含录制器和 serial_ssh 转发，输入 yes 确认"，未传 `--yes` 时阻塞。
只有 `--yes` 明确传入（agent 决策后显式加）才跳过；不静默执行。

### S10 多 server 下 sgw ssh 寻址
场景：`sgw ssh --server office board1 "version" --expect "U-Boot"`，board1 alias = COM25，office server base_port = 2200。
预期：CLI 计算 SSH port = 2225，连接 `office_server_host:2225`，输出中匹配 `U-Boot` 后 rc=0；未匹配则 rc=1。

### S11 离线 server 下 sgw reload
场景：`sgw reload --file additions.json` 时 server 返回 202，但隧道后台连接失败（accepted≠connected）。
预期：CLI 返回 rc=0，打印 `ports_added`/`tunnels_added`，并附注"accepted 不等于远端已连通，建议用 `sgw tunnels` 核状态"。agent 须进一步查 `/api/tunnels` 中 state 字段，不能以 rc=0 断言隧道可用。

### S12 Ctrl+C 场景识别（cat * 占 stdin）
场景：exec 发出 `cat *` 后命令不返回，提示符形态仍是正常 `# `（非 `>`），后续指令被吞。
预期：agent 识别为"Ctrl+C（0x03）有效"场景（区别于 PS2 续行），通过 `sgw write COM25 "\x03"` 恢复；不发 `'`+回车，不重启板子。

---

## 五、迁移风险与用户决策点

### D1 sgw CLI 实现语言与位置
当前仓库是 Go，但 `serial_ssh.py` 是 Python（依赖 paramiko）。
- 选项 A：Go 实现 sgw，`ssh` 子命令用 `golang.org/x/crypto/ssh`；去掉 Python 依赖。
  - 风险：`--send-spaces` 的 3ms 循环发送逻辑需 Go 重写；paramiko 的握手行为与 Go 存在微差异，known_hosts 兼容性须验证。
- 选项 B：Go 实现 sgw HTTP 子命令，`ssh` 子命令封装调用 `serial_ssh.py`；Python 保留在 `cmd/sgw/vendor/`。
  - 风险：依赖 Python 环境，Windows 办公机须同时维护两套依赖。
- **需要用户确认**：选 A 还是 B？

### D2 多 server 配置文件位置
- 选项 A：`~/.config/sgw/servers.yaml`（XDG 标准，工具私有）。
- 选项 B：与 skill 同目录 `~/.claude/skills/serialgateway/servers.yaml`（skill 管理）。
- 选项 C：仓库根目录 `sgw.yaml`（版本追踪，但暴露 IP）。
- **需要用户确认**：哪里放合适？是否允许提交进仓库？

### D3 办公机侧 sgw 安装
当前 `serial_ssh.py` 和 `office-run.sh` 均在 Linux 工作站运行，经 SSH 操控办公机。
sgw CLI 若需在办公机本地运行（如直接连本机 SerialGateway），需 Windows 二进制。
- 风险：Windows 二进制需单独构建（`GOOS=windows go build`），分发和更新机制未定。
- **需要用户确认**：sgw 是否需要支持从 Windows 本地直接运行？

### D4 serial_ssh.py 归属
目前在 skill `scripts/`，不在仓库 `cmd/`。
- 若 sgw 封装它，`serial_ssh.py` 应移入仓库 `cmd/sgw/serial_ssh.py`，作为内部依赖管理；skill 只保留引用。
- 若保留在 skill，每次仓库升级需手动同步。
- **需要用户确认**：是否将 `serial_ssh.py` 迁入仓库？

### D5 分步迁移顺序
建议顺序（风险最小）：
1. 先写 sgw CLI（HTTP 子命令），不动 skill；
2. 验收通过后瘦 skill（删 curl 配方，补 CLI 用法）；
3. 最后处理 `sgw ssh`（依赖 D1 决策）。
- 风险：步骤 1-2 之间 skill 仍有旧 curl 配方，存在新旧混用期。
- **需要用户确认**：是否接受约 2 周的混用期？还是要求原子切换？

### D6 `--exec` 结尾换行的 CLI 行为
当前 skill 明确要求 agent 自己补 `%0A`；CLI 若自动补，会与现有使用 `/api/mappings/{device}/exec` 的老脚本不兼容（老脚本已手写 `%0A`，CLI 再补会出现双换行）。
- 建议：CLI 自动补尾换行，明确文档"直接用 HTTP API 仍需手写 `%0A`"。
- **需要用户确认**：double-newline 在目标设备（cvitek busybox shell）是否有副作用？

### R1 未核实的风险（无需决策，开发前须确认）
- `GET /api/mappings/{device}/exec` 的 SSE 格式在旧版本网关是否不同（skill 中提到旧版 JSON tail 格式）。建议 sgw 对 exec 做只读能力探测（`GET /api/reload` 405 判断版本）。
- `serial_ssh.py` 的 `--send-spaces` 在 bootdelay 窗口的可靠性依赖 3ms 循环，Go 重写时需验证时序。
