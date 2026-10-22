# 原生 Windows SCM 服务：部署与验收

## 何时使用

用户明确要求停止旧网关、安装开机自启后台服务时使用。隔离热加载测试继续按 `api-hotload.md`，生产切换必须先获授权，会断开原串口 SSH 和隧道。

## 部署顺序

1. 通过既有 `office-pc` Session 0 查管理员权限、原程序路径/PID/创建时间、自启任务和现有服务。原 PID 每次重查，不沿用历史值。
2. 构建支持 `windows/svc` 的版本，先在独立目录、空 ports/空隧道配置注册临时 SCM 服务，真验证 `Start-Service`→HTTP→`Stop-Service`，然后删除临时服务。Windows mock 生命周期测试不能代替真 SCM。
3. 读取指定配置但不输出密码；核私钥绝对路径和全局端口。备份旧 EXE 与 YAML，记录 SHA256。
4. 停止已核身份的旧进程，替换 EXE，注册服务 `SerialGateway`，ImagePath 含绝对 EXE 和绝对 `--config`；默认 LocalSystem。设 delayed-auto、异常恢复，启动。新建/已有服务冲突先报告，不能覆盖不明注册。
5. 查 SCM Running、Auto/DelayedAutoStart、PID 对应 CommandLine、新二进制hash及配置hash未变；查真实 HTTP、全部配置串口 SSH 监听、local_forward 实际往返和各远端 SSH 握手。只看 `accepted` 不判隧道可用。
6. 用户未授权重启办公机时，验证配置与手动 SCM 启停即可；明确未进行整机重启验收。失败回滚旧 EXE/原启动方式，日志保留。

## 生命周期约束

- SCM `Stop`/`Shutdown` 不产生 `os.Interrupt`；与 CLI 共用 context 生命周期。同步绑定 HTTP 后才报告 Running，启动错误非零退出。
- SCM 默认 cwd 可能 System32。服务配置相对路径先按 EXE 定位，再 chdir 配置目录，保持 host_key/日志/录制器相对路径；CLI 不自动改 cwd。
- `ready` 回调捕获固定 channel+Once，接收侧可把接收变量设 nil；不要让迟到 callback 关闭 nil。
- 状态发送用 select，SCM 暂不读状态时仍处理 Stop；StopPending checkpoint 更新，真正清理完成才返回 Stopped。
- LocalSystem 能读本轮绝对用户 SSH key，且成功连接 relay；用户会话的网络盘/环境不继承。Windows toast Session 0 可能不可见，不宣称保留桌面提醒。
- 服务注册后用 Start/Stop/Restart-Service；旧 run.vbs/强杀restart脚本不能再创建并行CLI。二进制替换前先Stop-Service，Windows运行中EXE被锁。

## 2026-10-22 实机结果与故障边界

正式配置：`C:\Users\yicong.wu\Documents\SerialGateway\serial-gateway.yaml`，配置hash不变。备份目录为 `backup-service-20261022-162741`。服务 LocalSystem、Running、Auto+DelayedAutoStart=1，HTTP18080、六COM SSH及local_forward19825监听成功；真实SCM隔离启停与Windows生命周期测试通过，空JSON reload无新增且不重启。

未把以下两项混作“部署全部通过”：
- 首轮服务器15037被独立 `adb -L tcp:15037 fork-server` 占用，新 adb_reverse_tunnel持续 `denied by peer`。用户随后授权清理，核当前UID/完整cmdline/ss端口PID后仅SIGTERM该holder；新版自动重试接管，无需重启办公机服务。16:43:53日志确认forwarding，直接ADB协议 `host:devices-l` 返回OKAY和3台device。核验避免调用会自动起本地fork-server的ADB客户端；端口监听后再发原始协议。其它ADB实例和SSH会话保持不动。
- 10001已connected/forwarding，但目标192.168.42.1:22直接TCP连上后Read=0、无SSH banner；该目标侧问题与服务成功绑定是不同事实。其它串口SSH及10022代理握手通过，19825 HTTP返回403缺X-OpenCLI证明转发真实可达，并非业务成功。
