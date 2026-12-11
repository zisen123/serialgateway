# Windows 本机 ADB server 启动检查

## 范围与入口

用于验证 `adb_server` 启动期检查。配置契约以项目 README“启动时自动启动本机 ADB server”为准；`cmd/serial-gateway/adb_startup.go` 只为启动配置中的 named ADB TCP 转发运行一次后台任务，不接管 LAN 目标、其他端口或热新增隧道。Linux 不自动执行。

已有原始 `host:version` 应答就复用，不运行 ADB 客户端；只有拨号明确拒绝连接才允许启动。HTTP/SCM Running 不证明 ADB ready；后台错误仅 warning，停止时取消并等待启动器，不停止共享 server。

## 命令与平台陷阱

- `host:version` 长度为十六进制 `000c`。探测需验证 `OKAY0004` 和四位十六进制版本；EOF、FAIL、超时和非 ADB 应答不能当作未监听。
- Windows 网络错误为 Winsock `WSAECONNREFUSED=10061`，Go 的兼容 `syscall.ECONNREFUSED` 不是同一数值；按平台实现错误识别，不能仅靠 Linux mock 通过就判断 Windows 会补启动。
- 使用 `adb.exe -L tcp:localhost:5037 server`。AOSP 的 socket spec 不把 `127.0.0.1` 当作可创建的本地 hostname；普通 `start-server` 路径还会版本检查并可能 kill 不兼容 server。直接 `server` 路径绕过该版本替换，竞争占用时应失败，不主动停止已有进程。
- `server` 的 Windows launcher 会创建 detached daemon，等 ACK 后正常退出。CommandContext 取消只终止本次 launcher；ACK 前取消可能让子 server 自行退出。只读复探有界报告，不承诺子 server 一定存活，不 taskkill 进程树。
- ADB 输出重定向空设备，避免 daemon 继承 pipe 使 `Wait` 永不结束；launcher 配置无窗口，整体 startup_timeout 另约束检查和启动。

AOSP 依据：commandline.cpp 的 server 分支、adb_client.cpp 版本检查、socket_spec.cpp 的本地名称判断和 adb.cpp 的 Windows launch_server。版本差异仍须部署前用实际工具验证，源码核对不等于旧平台工具兼容性实测。

## 隔离测试

1. 跑 `go test -race ./internal/adb ./internal/config ./internal/http ./cmd/serial-gateway`：假 ADB server 使用临时回环端口，假 adb.exe 为测试程序副本，仅记录参数/环境；不运行真实 ADB，不访问 5037/15037。
2. 覆盖已有服务零 exec、拒绝非 ADB 占用、并发幂等、启动失败/退出0但未就绪、取消后复探、参数与环境清理、绝对路径和脚本拒绝。
3. 应用注入 worker 验证 disabled 不触发、后台检查不阻塞 ready、失败不退出网关、停止时 cancel+join；PUT 全局配置变更返回400且不改内存。
4. Windows 专属测试覆盖 Winsock10061、UNC/设备路径/无扩展名拒绝及 PE DLL拒绝；须 build-tag，不用运行时 Skip 掩盖编译差异。Windows app、adb test、application test 交叉编译，再跑 Windows `go vet`。
5. 全量 `go test -race ./... -skip '^(TestRealPort|TestSSHEcho)'`，保留各阶段退出码。

## 部署前必须确认

- `executable` 用可信本地磁盘的绝对 `.exe`，保留 AdbWinApi/AdbWinUsbApi 等伴随 DLL；LocalSystem 不继承用户 PATH。拒绝 UNC、网络盘、设备路径、脚本、DLL和无扩展文件，避免网络等待或 PATHEXT 替换已验证文件。路径检查不构成恶意本机管理员/同账户进程的密码学认证，目录 ACL 另核。
- LocalSystem 使用自身 profile 的 `.android/adbkey`，手机可能显示 unauthorized；协议 ready 只证明 server运行。不能擅自复制用户私钥或更改服务账户；授权处理需用户决定。
- 不停止已有共享 ADB 来模拟空 server。真实启动实测应在明确授权的隔离环境进行；生产服务升级和重启走 [[windows-service.md]]，不能重复套用此前的部署授权。

## 2026-11-18 本轮结果

本地模块与启动生命周期三轮测试、最终全量 race 和 go vet 通过；Windows amd64 app/adb test/application test 交叉编译及 Windows go vet 通过。前轮办公机SSH查询失败后停止，后续用户授权下次启动版本暂存时原office-pc恢复可达：核真实ADB路径 `C:\adb\platform-tools\adb.exe` 及两DLL存在，Windows假ADB/应用生命周期测试真实运行rc0。新版安装至独立版本目录并更新SCM下次ImagePath，YAML写入ADB绝对路径，未重启或停止当前PID5428，8个mapping保持；详见 [[windows-service.md]] 的“不中断当前服务”。未运行新版生产、未启动真实ADB，LocalSystem设备密钥授权和下次自动补启动尚未实机验收。
