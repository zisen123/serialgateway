# ADB 反向转发端口回收：隔离验收

## 触发与契约

用于验证 `remote_port_policy: reclaim_adb`。配置资格、主机密钥 pin、平台/权限限制和生产切换方式以项目 README 的“ADB 转发端口被抢占时自动回收”为准。默认 retry 保持 Manager 禁用旧通用清理；不能将 `disableRemoteCleanup` 放开当作新策略实现。

2026-10-30 现场：办公机 5037 原始 ADB `host:devices-l` 返回两台 device，工作站 15037 却返回 OKAY+空列表。`ss` 确认 15037 的本用户 holder 是 `adb -L tcp:15037 fork-server server ...`；网关每 30 秒 `denied by peer`。这证明该轮在转发链路失效，不证明所有 denied 都因占用。只读取证后未清理生产 holder。

## 本地隔离验证

1. 测试以临时端口和自有 stub EXE（名字 adb、精确 server argv）模拟占用，不能运行真实 adb、占用生产 15037 或连接真实办公机。原始 ADB 查询不会自动起 server；ADB CLI 离线探测可能反过来抢住端口。
2. 运行 `go test -race ./internal/tunnel ./internal/config ./internal/http`。Linux 专属脚本测试须用 build tag 隔离，运行时 Skip 不能解决 Windows 的 syscall 编译错误。
3. 运行 `go test -race ./... -skip '^(TestRealPort|TestSSHEcho)'` 做全量回归；构建 Windows 独立测试 EXE 和 tunnel test binary，不上传或替换生产程序。
4. 正例核合格 holder 经 pidfd 一次 TERM 后退出、端口释放；另一个 stub/端口保持存活。独立 SSH fixture 执行真实内嵌脚本，核 shell 引号、JSON/rc 和取消链。
5. 拒绝分支必须覆盖：未知/非 adb、错误 argv、原生 5037、通配/IPv6监听、不同 UID/root、不可归属/可见共享 holder、PID 变化、不支持 pidfd、父通道失效及新 holder；忽略 TERM 时有界失败、不升级 KILL。无 pin/错 pin、默认零 session、30 秒跨重连冷却和已有策略修改拒绝也需覆盖。

成功判据：全部测试退出 0，无 race；Windows app/test 均编译通过；生产 PID、服务配置及占用进程未被修改。Windows 交叉编译不等于办公机实测，Linux stub 不等于真实 ADB server 验收。

## 本次踩坑

- 旧 `killRemotePortHolders` 按 ss 的 PID 进行 TERM/KILL，缺 UID/EXE/socket/PID复用验证；f25ae8e 的 Manager 刻意禁它。新回收必须独立接入 Listen 失败路径，默认不远端 exec。
- 自动停止远端进程之前先补 SSH 主机密钥 pin；原隧道默认忽略 host key 的历史行为不是新写操作可信依据。只采候选 key 不自证信任。
- `context` 取消仅 `Session.Close` 不能打断 `NewSession`/exec 无应答，回收超时关闭本轮 SSH 连接；远端脚本自己也须超时，SSH断流不能触发迟到 TERM。
- 本机 Python 3.8 缺原生 `os.pidfd_open`，兼容回退须限制系统调用编号对应的已验证架构和 64 位用户态指针宽度，未知 ABI fail closed。pidfd保护 PID 复用，不消除目标在最后身份核验后 exec 的窗口。
- 测试辅助进程未退出时读取 `bytes.Buffer` 与 os/exec 拷贝 goroutine 竞态；用带锁 buffer/管道，并有界 Wait 后分析。静态禁止信号调用时别把注释里的说明词误判成实际调用。
- 新测试先后通过不证明全量永远稳定；一次拒绝原因由 argv_mismatch 变成 conflicting_listener，原失败未复现、根因未证实。候选包括 /proc seq_file 并发采样重复输出同 socket，或临时端口分配/释放窗口的真实冲突。实现仅对完全相同 inode/地址类型/UID 条目去重加固，不放宽不同 inode 或通配/IPv6 的拒绝；相关三轮测试通过，但不能据此宣称原根因已修。

## 2026-10-30 验证结果

- 最终全量 `go test -race ./... -skip '^(TestRealPort|TestSSHEcho)' -count=1` 与 `go vet ./...` 通过。此前一轮 `TestReclaimScriptRefusesWrongProcessIdentity/argv0_differs` 原因断言偶发失败（预期 argv_mismatch，实际 conflicting_listener），拒绝分支没有发信号；做同 inode 条目去重加固后，相关三轮测试与最终全量通过。原失败根因未证实，不宣称已彻底消除环境/采样瞬态。
- Windows amd64 独立 app/test 交叉编译和 `GOOS=windows go vet ./...` 通过；未上传办公机或执行真实 Windows 验收。
- stub 回收、拒绝/无升级信号、有界停止与真实内嵌脚本的本地 SSH fixture 端到端通过；默认零 exec、冷却/立即重绑、配置拒绝/API整批无副作用均已覆盖。
- 同 UID 非 dumpable 进程的 fd 可能不可读：不凭亲缘/comm猜测排除，脚本只证明可读取 holder 的归属，不声称全系统唯一。仅对正证 ADB holder TERM，隐藏共享导致监听未释放时有界失败；不对隐藏进程发信号。
- 收尾 API `/api/mappings` 仍返回 200，生产占用者 PID 2212203 仍在；本轮未改变办公机配置/服务，未清理生产 ADB holder，未进行真实 ADB 回收。

## 2026-10-30 办公机生产部署

用户明确授权后完成 SCM 升级。备份在办公机 `C:\Users\yicong.wu\Documents\SerialGateway\backup-reclaim-20261030-ZUHA8J`；仅改 ADB section 的策略/指纹，其他 YAML 保持一致。原 PID5584，最终 PID28700、Session0、LocalSystem、Running、Auto+DelayedAutoStart=1。程序 SHA256 `0f86485b322a6d018ee17ea28bbe8931128e68e9e7e6a1756765e25fc4ba0aa9`，最终配置 SHA256 `a202f31412e0dfeb001226ea89596a2b0e4bdf216f0c3334d78e236a49c30099`。

- Linux 全量 race 回归通过；办公机新测试 EXE 的策略/pin/cancel/rebind测试 rc0，独立空资源临时 SCM 的 Start→HTTP→Stop→delete 真实通过，再切生产。COM48 原只在内存，重启后显式 reload 按原115200恢复，不偷偷改 ports YAML。
- 首轮 pin 本机可信 ED25519，Paramiko 握手也确实选它；但 Go x/crypto SSH 默认协商 ECDSA，导致指纹不匹配、拒绝建立 ADB 隧道且没有执行回收。用同一 Go SSH 协商与本机三种可信公钥指纹逐一比对，确定 ECDSA 后仅修正 pin并重启，不关校验。**配置 pin 必须对应实际客户端协商的算法**，另一个客户端成功的候选不保证相同。可信来源仍是服务端本机公钥，不是未知 keyscan。
- 17:20:58 日志先 `attempting ADB port reclaim`，随后 `ADB port reclaimed` 和 `forwarding 127.0.0.1:15037 → 127.0.0.1:5037`。本地旧 holder PID2212203退出，未执行手工 TERM/旧清理。17:24两端原始ADB协议设备一致：`beef4748`、`dc100_tde` 均 device。
- 原9个mapping设备/端口/波特率保持，本机与工作站全部串口SSH横幅通过；10006/10022横幅通过，opencli19825 HTTP403证明真实转发可达。10001仍无SSH横幅，与部署前相同，未把目标侧异常冒充修复。
- 两次 SCP `lost connection` 均先从原office-pc只读核上传文件/本任务终态/SCM PID，确认尚未上传/执行后仅重试上传或只读验证。没有重跑生产部署，也没换桌面通道。全部实际脚本最终完整rc0。

取证目录：本机 `/tmp/sg-reclaim-deploy-20261030-ZUHA8J`，办公机 `%LOCALAPPDATA%/Temp/sg-reclaim-deploy.UwmQ12Sk`。目录含认证配置快照，不整目录提交/公开；安全摘要和验收JSON可单独归档。未重启整机、未发送串口设备命令，以上只证明本轮服务恢复与实际回收成功，不保证未来所有网络/respawner场景。

## 生产应用

用户明确授权后再升级二进制/维护启动 YAML/重启 SCM；不通过默认 DELETE/reload 改既有隧道。完整流程见 [[windows-service.md]]。回收仍无法制止持续自动起 ADB 的 watcher；新 holder 不追杀父进程，应另查调用者并单独授权处理。
