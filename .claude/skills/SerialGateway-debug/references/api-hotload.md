# API 热加载：隔离验收 playbook

## 适用与边界

用于验证新串口/隧道可通过 API 增量启动，且无需替换已有实例。请求结构及持久化约定以项目 `README.md` 的“热加载新串口和隧道”为准：JSON 只含资源，空请求体读取启动 YAML；省略项不删除，已有项不重建，JSON 不写回 YAML。

- `202` / `accepted` 只确认后台隧道请求登记；串口 SSH 已绑定不等于物理 COM 已打开。
- 测试版初始使用 `ports: []` 且 `serial_discovery.enabled: false`，禁用全部生产隧道，使用独立工作目录、配置、host key、日志和录制目录。自动发现专项验收另按 [[serial-discovery.md]]。
- 隧道协议测试使用本地 SSH relay/echo fixture。串口映射使用不存在的 COM 编号，只验证握手，不开 session、不调用 `/write` 或 `/exec`。
- 二进制升级、全局端口/认证/默认值变化仍需获明确授权后重启；新增资源优先 API。

## 前置检查

1. 保存原进程 PID、创建时间、EXE 路径，以及原监听的地址/端口/owner。只读查询原 `/api/mappings`；先确认能访问，不能把查询失败变成空快照后宣称原服务完好。
2. 若要验收服务器侧路径，列出原远端转发并做只读可达性基线。TCP 建连/SSH 握手不是串口会话，不发送设备命令。
3. 使用既有 `office-pc` 系统 SSH alias 和 [[/home/yicong.wu/.claude/skills/serialgateway/scripts/office-run.sh]]；端口/身份/主机密钥校验遵循 alias，不自动回退桌面通道。
4. 本地与办公机均创建新目录，已有目录拒绝覆盖。上传测试 EXE 后核 SHA256；不复制生产配置或密钥、不写生产部署目录。

判据：原服务身份与监听已留档，测试目录为空且唯一，两个 EXE 的上传 hash 一致。失败时停止，不靠重启、杀端口占用者或换 SSH 通道绕过。

## 执行

### 一键隔离验收

从项目根运行：

```bash
bash .claude/skills/SerialGateway-debug/scripts/office-hotload-test.sh --go /home/yicong.wu/go/bin/go --output /tmp/sg-hotload-validation-新标识 --count 3
```

先看 `--help`；`--plan-only` 只做本地准备/计划，不构建、不连接办公机。`--repo`、`--runner`、`--ssh` 可显式指定，`--output` 必须是不存在的目录。结果保存在本地输出目录的 `result.txt`、完整 rc/stdout/stderr 和 `download/evidence/summary.json`，远端目录保留。

本地封装回归：`python3 -I .claude/skills/SerialGateway-debug/scripts/test-office-hotload.py`；使用 fake Go/runner/SCP，不连接办公机。它验证参数边界、拒覆盖、完整状态门禁和日志保留，不执行 PowerShell。

**自动范围**：脚本核原 CIM 进程身份/监听、测试 fixture/smoke 与测试进程清理，不读取原 `/api/mappings`，也不探测生产服务器侧转发。上文要求的原 HTTP 映射和远端可达性需在同一授权范围内另做只读核验；不能由脚本成功代替这些证据。本轮新封装仅做本地 mock 与 PS 静态/BOM 检查，实机证据来自案卷中的原始流程，不宣称新脚本已重跑 Windows。

PowerShell 退出码、数组 splat、BOM 与原始日志判定统一读取 [[/home/yicong.wu/.claude/skills/serialgateway/references/ssh-office-pwsh.md]] 的“脚本参数与子进程退出码”。项目脚本只复用现有 runner，不另建通用 SSH 包装器。

### 验收覆盖

1. `go test -race ./... -skip '^(TestRealPort|TestSSHEcho)'` 建立不触碰真实串口的本地回归基线。Windows HTTP 测试程序运行 `TestReload|TestPutConfig|TestDeleteTunnel|TestDeleteSerial`：三种隧道、幂等、端口冲突回滚、YAML 默认值、PUT 边界及删除；不使用真实 COM。
2. 在独立网关 POST JSON 新资源，查询 mappings/tunnels；新串口应展示请求波特率和 SSH 监听，新串口应出现在所有 `serial_ssh` 转发表。
3. 保持一条已验证的测试连接，再追加第二资源。原连接必须继续往返；重复相同请求的新增列表应为空，不能只看 HTTP 成功码。
4. 验证冲突名称、改旧波特率、端口冲突/无效私钥：请求拒绝，配置未改变，旧资源仍可用。密钥路径须持续可读；当前每次 Prepare 会重新校验。
5. JSON 请求后比较测试 YAML hash，确认未持久化；再修改测试 YAML 并空请求 reload，确认新项启动、遗漏旧项保留、运行期 HTTP/CLI 覆盖保持。

## 成功判据

同时满足才判成功：

- 子进程完整退出码为 0，预期测试/业务标记完整，summary 报成功，清理也完成。
- 新隧道 TCP 往返或 SSH 握手成功，重复/追加测试证明原**测试**长连接存活。
- 测试映射 `connected=false`，没有物理 COM 打开操作。
- 原进程 PID、创建时间与路径相同；基线原监听仍由原 owner 持有。映射排序后比较，Go map 返回顺序差异不是状态变化。
- 所有本次测试 PID 已退出，原服务仍可达；若测试了远端路径，也核原转发可达性。

**证据边界**：前后快照和末次探测只证明两次采样时状态相符，不能证明生产链路全过程绝无瞬断。本地 relay 验证不等于外网 sshd/GatewayPorts 验证；Windows 测试通过不等于真实串口读写已验证。

## 失败取证与清理

- 保存阶段、完整退出码、stdout/stderr、前后快照、summary 和测试实例身份。退出码缺失、SSH 断流、summary 缺失或归属不明都不是成功；通过同一已配置通道只读核终态后再决定后续，不盲重跑。
- 日志 `PASS` 但 `ExitCode` 为空：先核当前进程和原始日志，按桥接 reference 修正退出码获取方式；不能改成“空值即 0”。
- `accepted` 后远端监听失败：看后台错误及实际 bind。Manager 默认不执行远端 holder cleanup；显式 `reclaim_adb` 仅按 README 的受限 ADB 归属验证回收，保持旧通用清理禁用。新策略验收仅使用自有 stub/临时端口，见 [[adb-port-reclaim.md]]；不为新项杀旧服务。
- 清理仅针对本次登记的 PID，核**创建时间 + EXE 路径**后停止。PID 消失表示已退出；PID 被复用/路径不符则保持现场并报失败，不按进程名批量杀。
- 二进制、配置、host key、录制器均留在测试目录，保留日志。归档时不搬 EXE/私钥进 skill；确认归属并获授权后才删除测试目录。

## 按名称删除隧道

接口与请求示例以 `README.md` 的“删除隧道”为准。新增删除验收使用 `go test -race ./internal/http -run TestDeleteTunnel`，只操作测试 relay，不能拿生产管理隧道做试删。

- 先建立目标与保留隧道的测试长连接；DELETE 后目标连接关闭、监听释放，保留连接仍可往返。删除 serial logical 时所有 delta 子连接均关闭，但本地 COM 映射保留。
- 删除不写 YAML；内存保留禁用槽，避免无名列表项位置变化。空 JSON / 无关新增不复活删除项；同名或换名称可重新使用已释放端口，重读 YAML 恢复原项。
- 释放 registry/端口预留前等待所有 children.Stop，删除开始/完成淘汰过期 Prepare 计划；Remove 与全局 Stop 共用每 entry 的一次性清理，避免重复停止和漏关。Snapshot 可显示 deleting，Runtime 串行事务保护配置一致性。
- 名称可能含斜杠/空格/中文，按单个 URL path segment 转义，再由 EscapedPath/PathUnescape 读取；不能先解码再按斜杠切开。旧位置名如 reverse_tunnels[0] 同样转义。
- 删除当前管理入口的反向隧道，会关闭正在承载 DELETE 响应的连接，客户端可能未收到200；操作前确保其他管理通道可达，删除后从其他通道确认。

## 串口删除与重添

运行 `go test -race ./internal/http -run TestDeleteSerial` 验证同批两口共享一个 SSH child、跨多个 serial logical、最后一口空 logical、YAML恢复与录制器关闭。Windows隔离脚本同时执行这些测试，并只删除测试高 COM 的映射、核另一口保持与端口复用。

- 删除同步停止录制器：先阻止新入队，再等待队列排空和文件Close；只close(stopCh)不能保证立即重添/trim不会撞旧writer。Linux允许打开文件rename，需额外检查原文件句柄 `os.ErrClosed`，不能把rename成功当跨平台关闭证据。
- 取消远端forward成功后才提交持久集合/释放预留；拒绝或超时保留重试状态，不能第二次因local集合已删而误报成功。跨logical部分成功需按真实child ownership更新。
- 删除时不关闭共享child SSH；只关闭该forward监听和活跃连接。网络中断后重连不能恢复已删forward；无应答CancelForward有界返回，重复请求共用同一次取消状态，避免goroutine积累。
- Session.Close是永久停止，Open先检查closed；reconnect等待可取消，醒后检查代际状态。旧重连不能在DELETE之后重新打开COM；重添使用新session。
- Runtime停服先取消隧道网络任务，再等待事务锁，避免持锁等待CancelForward的DELETE挡住Shutdown。

## 实现约束与原因

- **不可变快照**：替换 HTTP 指针不会影响持旧指针的 manager/session；原地写共享配置引入 race。Runtime 串行事务，每个 session 使用创建时快照。
- **增量转发**：append 活跃 forwards 不会创建 listener。serial 热增只为 delta 建独立子连接，保留旧连接，代价是连接数增加；DELETE 串口会局部撤销全部 serial_ssh 的对应 forward，保持同 child 其他原连接；不再仅停止本地映射。
- **启动失败回滚**：SSHServer 同步 `net.Listen` 后才发布映射；recorder 在开放监听前附加，避免客户端提前打开串口的竞态。后续端口失败只停止本批新建映射，隧道尚未 Commit。
- **YAML 默认值**：reload 解析原始 YAML，再按 live 配置合并；提前 `config.Load` 会把默认 `reverse_tunnel.local_port` 绑定到磁盘 HTTP 端口，覆盖 CLI 实际端口。
- **握手连接回收**：glider `Close` 仅跟踪已完成 SSH 握手的连接；Stop/回滚需额外关闭所有已 Accept 的 raw TCP。
- **有界停止**：`ClientConfig.Timeout` 只约束 TCP connect；SSH banner/auth 还需 deadline、context 取消时 Close。重试用 select/timer；主动 Close 时解除 AfterFunc，避免长上下文积累回调。
- **Linux 编译边界**：`t.Skip` 不能阻止编译 Windows `SysProcAttr.HideWindow`；实现与测试均由 build-tag helper 隔离。

## 实战案卷

- Windows 隔离验收、两次脚本取证与成功复验 → [[../../../../docs/validation/2026-10-22-api-hotload-office/README.md]] @ 工作区 `serialgateway`；保存 summary/日志/快照，测试连接存活、原状态前后相符，未测真实 COM。
- 串口/隧道删除的维护脚本实机验收 → [[../../../../docs/validation/2026-10-22-resource-delete-office/README.md]]；20项HTTP各3次、独立程序删除smoke与Windows取消失败/服务生命周期回归通过，正式服务保持不动。PS空JSON slice可能为null，计数需过滤null而不是 `@($null).Count`。
