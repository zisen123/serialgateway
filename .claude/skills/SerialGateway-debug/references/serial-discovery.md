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
- 自动发现逐设备事务：不能让一个端口绑定失败回滚整个扫描，更不能为修复它重启旧映射。显式配置优先使用其原波特率，扫描不覆盖；配置内原启动失败设备不应阻挡其他新发现。
- 枚举 API 不接受 context。每轮只允许一个调用；取消时丢弃其结果并立即结束扫描 worker，系统调用最多延续到自然返回，不能按扫描间隔不断派生新的挂起枚举。
- `ports: []` 不再单独代表禁用串口：普通隔离配置必须同时保持发现关闭；只有本流程真实枚举阶段才显式开启，并遵守随机认证/不开 session 的边界。
- 隔离端口不能假设 Windows `bind(0)` 总在 49152 以上或大于 SSH base：本轮旧 smoke 实际在“随机端口不足以映射高 COM 编号”预检失败，随后独立短采样拿到 3336–3338。改在明确窗口 30000–39999 有界寻找端口、跳过全部状态占用并独占绑定预留；绑定失败关闭本次 listener 后继续，不杀占用者。首轮失败证据保留，新目录重验，不能将 fixture PASS 当整轮成功。

## 维护入口

```bash
bash .claude/skills/SerialGateway-debug/scripts/office-hotload-test.sh \
  --discovery --count 3 --output /tmp/sg-discovery-全新标识
```

先加 `--plan-only` 核计划。`--discovery` 在原热加载/删除验收之外交叉编译 core/config/application 测试程序；expected 名单由源码生成，与 Windows `-test.list` 集合及每项 PASS 次数逐一核对，禁止跳过。默认流程仍关闭发现。真实 CLI 阶段取独立 SSH base，测试大小写不敏感排除、跨周期 DELETE 抑制和显式恢复；生产 HTTP/hash/服务器远端对照仍须另做只读取证。

实机结果以案卷为准；脚本落盘或离线 fake 合同通过不代表 Windows 已验收。
