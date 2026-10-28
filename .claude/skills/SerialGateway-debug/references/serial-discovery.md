# 自动发现串口：实现与隔离验收

## 使用条件

开发/验收 `serial_discovery` 时使用。配置和生命周期契约以项目 `README.md` 的“自动发现串口”为准；源码功能存在不代表办公机正式服务已升级。

## 隔离顺序

1. 只读保存正式 SCM 状态、PID/创建时间/EXE、监听 owner、映射/隧道、EXE/YAML/host key hash。映射查询失败即停止，不把失败转成空基线。
2. 用 mock 枚举覆盖启动/周期发现、失败重试、排除、手动删除抑制、显式恢复及停止竞态。Linux 全库回归明确 `-skip '^(TestRealPort|TestSSHEcho)'`：工作站的 2203 可能是真实生产串口反向转发，测试名虽写 localhost，仍可能打开 COM。
3. 办公机沿用既有 `office-pc` + `office-run.sh` 文件入口；独立 EXE、全新 Temp/cwd、空 YAML `ports`、禁用全部隧道、独立日志/录制/host key。
4. 验收真实枚举时启用发现，但使用不同 SSH base，先检查每个目标端口无占用；随机强密码仅留在测试配置，不输出到案卷。只读 SSH banner，不认证、不创建 session、不发 `/write`、`/exec`，全部测试映射必须 `connected=false`。
5. 用测试实例的 `/api/ports` 作为与 Go 枚举器同源的期望集合。PowerShell 注册表串口列表可辅助，不强制与 SetupAPI 枚举一致。先稳定采样，再核自动映射和 base+COM 端口。
6. 只删除测试实例的一个映射，观察至少两个扫描周期不恢复；其他映射身份和波特率保持。显式带 JSON 添加该设备恢复。测试 YAML hash 不变。
7. 清理仅本次已记录 PID/创建时间/EXE，保留证据；再次核正式进程、监听、映射、配置与 host key hash，以及服务器侧原转发可达性。采样一致只证明采样时未变，不证明全程绝无瞬断。

完成条件：Windows mock 每个预期测试各运行指定次数、无跳过/失败，完整退出码为 0；真实枚举/自动映射、删除抑制/恢复、测试进程退出及正式基线对照全部通过。真实 COM 打开/读写、真实拔插和正式部署分别授权，本流程不包含。

## 实现约束

- 删除抑制与发现添加在同一个 Runtime 事务锁下检查/提交，避免扫描旧结果在 DELETE 返回后立刻复活设备。远端取消部分失败也抑制发现，继续显式 DELETE 清理。
- core 测试使用 `slog` 标准 handler 不代表 CLI 的自定义日志并发安全。本轮真实 CLI 监听HTTP但请求超时后，本地阻塞 writer 复现 `compactHandler.WithAttrs/WithGroup` 的 `h2 := *h` 复制 locked `sync.Mutex`：原日志解锁后副本仍永久阻塞。派生日志需共享同一个 `*sync.Mutex`，初始化于 handler 创建，测试在持锁输出期间派生、释放后确认两者完成，并核并发输出和属性隔离；全库 vet 的 copylock 不能只当无关旧告警忽略。Windows 未取进程栈，不据此宣称所有 HTTP 超时的唯一根因。
- 自动发现逐设备事务：不能让一个端口绑定失败回滚整个扫描，更不能为修复它重启旧映射。显式配置优先使用其原波特率，扫描不覆盖；配置内原启动失败设备不应阻挡其他新发现。
- 就绪轮询按真实 elapsed 限制总窗口，单次 HTTP 另设短超时；`循环200次 × 每次5s` 并不等于20秒。首个失败保存phase（进程/owner/异常），终态超时进入核身份清理。扫描取消不意味着HTTP就绪，监听存在也不代表handler能回应。
- 枚举 API 不接受 context。每轮只允许一个调用；取消时丢弃其结果并立即结束扫描 worker，系统调用最多延续到自然返回，不能按扫描间隔不断派生新的挂起枚举。
- `ports: []` 不再单独代表禁用串口：普通隔离配置必须同时保持发现关闭；只有本流程真实枚举阶段才显式开启，并遵守随机认证/不开 session 的边界。
- 中文 PS5 文件必须 UTF-8 BOM，既有 runner 对用户文件原样上传；无 BOM 的中文异常文案可能导致 ParserError，不把脚本未解析当作进程清理成功。
- 清理同时比较 CIM `CreationDate` 与 .NET `Process.StartTime` 时，前者精度为微秒、后者为 100ns；本轮同一PID时间分别 `.4969810Z` / `.4969814Z`。先核 CIM 原始值与登记一致，打开原进程句柄，再以共同微秒精度及完整 EXE 路径核身份，随后使用句柄停止，不能为通过检查忽略创建时间。
- 隔离端口不能假设 Windows `bind(0)` 总在 49152 以上或大于 SSH base：本轮旧 smoke 实际在“随机端口不足以映射高 COM 编号”预检失败，随后独立短采样拿到 3336–3338。改在明确窗口 30000–39999 有界寻找端口、跳过全部状态占用并独占绑定预留；绑定失败关闭本次 listener 后继续，不杀占用者。首轮失败证据保留，新目录重验，不能将 fixture PASS 当整轮成功。

## 维护入口

```bash
bash .claude/skills/SerialGateway-debug/scripts/office-hotload-test.sh \
  --discovery --count 3 --output /tmp/sg-discovery-全新标识
```

先加 `--plan-only` 核计划。`--discovery` 在原热加载/删除验收之外交叉编译 core/config/log/application 测试程序；expected 名单由源码生成，与 Windows `-test.list` 集合及每项 PASS 次数逐一核对，禁止跳过。默认流程仍关闭发现。真实 CLI 阶段取独立 SSH base，测试大小写不敏感排除、跨周期 DELETE 抑制和显式恢复；生产 HTTP/hash/服务器远端对照仍须另做只读取证。

## 2026-10-28 实机结果

`4212689` 干净源码构建的 Windows 测试版在独立 Temp 完整验收：57项各3次（171次PASS），发现COM25/46/47、排除COM3、DELETE抑制跨5385ms、显式恢复19200且默认不覆盖、全部测试映射connected=false、YAML未写、测试进程全退出。正式PID27296、八映射、原隧道/监听及EXE/YAML/host key hash前后保持，未正式部署。

案卷：[[../../../../docs/validation/2026-10-28-serial-discovery-office/README.md]]；同时保留首轮端口预检失败和第二轮真实CLI阻塞证据，不只归档最终PASS。实机范围不含真实COM打开/读写、真实拔插和整机重启。
