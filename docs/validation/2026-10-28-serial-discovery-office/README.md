# 2026-10-28 自动发现串口：办公机隔离验收

## 范围与被测版本

用户授权按已确认方案实现、提交并在办公机隔离验收。本轮不替换正式 EXE、不重启正式 SCM、不修改正式 YAML/host key/映射，不打开或读写真实 COM，不进行真实拔插。

功能提交：`04d0f1db211485746188172f73707fdaa2dd20ca`（`feat/api-hotload`）。在全新本地 clone 中 detached checkout 该提交、保持工作区干净，构建独立 Windows EXE 和测试程序，避免原工作区已有未提交 skill 改动影响 Go VCS 元数据。原有 `windows-service.md` 修改保留且不混入功能提交。

## 契约

详见项目 `README.md` 的“自动发现串口”。`serial_discovery.enabled` 默认关闭，启用后启动/周期扫描、自动映射但按需打开物理 COM；默认间隔 5s。排除大小写不敏感且精确匹配规范 COM，显式端口及波特率优先。各设备失败独立重试；拔出保留映射。DELETE 后本次运行抑制扫描重添，取消远端转发失败也先抑制；显式添加成功解除，不写 YAML。

## 本地验证

- `go test -race ./... -skip '^(TestRealPort|TestSSHEcho)'` 通过，明确跳过可能经 localhost 生产反向隧道打开真实串口的两类测试。
- 19 项 `TestDiscovery*` 竞态重复 10 次通过；HTTP 热加载/PUT/删除兼容测试重复 10 次通过。
- config/core/http/application 相关包 `go vet` 通过，Windows application 测试交叉编译通过。
- 隔离封装 10 项离线 fake 合同测试通过；PS5 脚本 UTF-8 BOM 和 Bash 语法检查通过。
- 在改动目录 `git log` 对照 `f25ae8e` 独立审查：无已确认的新增实质缺陷。枚举 API 不接受 context，取消时循环退出并丢弃迟到结果，最多一个系统调用等待自然返回；不宣称任意文件 I/O 永久阻塞也可立即取消。

## Windows 执行

```bash
bash /tmp/sg-discovery-source-04d0f1d/.claude/skills/SerialGateway-debug/scripts/office-hotload-test.sh \
  --repo /tmp/sg-discovery-source-04d0f1d --discovery --count 3 \
  --output /tmp/sg-discovery-office-04d0f1d-20261028
```

预期：HTTP 22 项、core 19 项、config 3 项、application/Windows service mock 10 项各重复 3 次，无跳过且完整 exit 0。独立 CLI 开启 1s 扫描，空 YAML ports、全隧道禁用、独立日志/recorder/host key，以自身 `/api/ports` 同源枚举核映射；只读 TCP SSH banner，不认证/创建 session。大小写不敏感排除、DELETE 跨至少两个周期不复活、其他映射保持、显式恢复 19200 不被默认覆盖、排除项显式添加、YAML hash 不变均纳入终态门禁。

首轮在 `C:\Users\yicong.wu\AppData\Local\Temp\serialgateway-hotload.3i1PSoX7` 完成全部 54 项各 3 次（162 次 PASS），fixture/hash 门禁通过，测试 EXE 元数据 `vcs.revision=04d0f1d`、`vcs.modified=false`。之后旧 smoke 的 `ReservePort` 因“随机端口不足以映射高 COM 编号”失败，完整 runner/summary exit 1；尚未启动真实枚举 CLI，不能判整轮成功。原进程/监听及清理门禁均通过，失败证据保留在 `/tmp/sg-discovery-office-04d0f1d-20261028`。

端口预留修正提交 `bfa318e93da414e1c8928d3d98d7b747b6e57826`：在 30000–39999 显式窗口有界寻找端口、跳过任何状态占用、独占预留，失败关闭本次 listener。随后短独立采样的 `bind(0)` 返回 3336–3338，证实不能假设常见高动态范围，但并不证明首轮具体低端口值。重新用该提交干净 clone、新输出 `/tmp/sg-discovery-office-bfa318e-20261028` 完整验收。第二轮全部 54 项各 3 次及旧增删 smoke 通过，但新真实发现 CLI PID19620（独立HTTP30471、base44000）HTTP监听存在而请求超时、日志文件为空，未通过自动发现验收。已核测试实例 PID/创建时间/EXE 并只清理它以触发本轮终态；本地阻塞 writer 确定性测试已证实日志 `WithAttrs`/`WithGroup` 复制 locked mutex 后派生日志永久锁死（各重复 3 次均失败）；该旧问题会被新增 main/扫描日志并发触发。实际 Windows 进程未取得栈，不能证明它是此次超时的唯一原因。完整第二轮终态 exit1/清理true/生产保持true，错误“发现网关启动即退出”是在人工仅停止已核测试PID后产生，不代表原初启动即退出。修正日志共享锁及脚本总时间上限后将在新目录重新验收。

## 日志修正后的复验

提交 `4212689d59b14650015ee28f7dadfeee21dedc15` 将自定义 text handler 派生锁改为共享 `*sync.Mutex`，新增持锁派生、并发输出及属性/组隔离 3 项回归，并将两处 HTTP 就绪等待改为真实 elapsed 30s 上限。局部日志 `-race -count=20`、安全全库 `-race`、全库 `go vet ./...` 和封装 10 项 fake 合同通过；日志修复独立 review 无已确认新增缺陷。

从该提交干净 clone 构建，第三轮输出 `/tmp/sg-discovery-office-4212689-20261028`，远端 `C:\Users\yicong.wu\AppData\Local\Temp\serialgateway-hotload.q7zW39cV`。**完整验收通过**：57 项各3次（共171次PASS）、全部 fixture/list/hash/smoke/清理门禁为true，runner/summary完整exit0，无FAIL/SKIP。

真实 CLI 使用HTTP34799、SSH base44000、扫描间隔1s（默认仍5s）、小写配置排除COM3：Go枚举COM3/25/46/47，自动映射COM25/46/47到44025/44046/44047，录制器创建且全部connected=false。测试DELETE COM25后观察5385ms、2次有效采样，仍物理存在但不恢复；COM46/47映射保持。显式重添COM25 baud19200并跨周期验证不改回115200，再显式添加排除COM3；最终四个测试映射全connected=false，YAML hash不变。独立host key与正式hash不同，测试PID42496等本次程序已退出。

被测EXE SHA256：`e4996de6559d572dbd674d297667d957afc26399772b66f7401d07dc5756f776`；Go元数据为`4212689`、`vcs.modified=false`。仓库只归档脱敏证据，不存EXE/随机密码。

## 正式基线与证据边界

验收前正式服务 PID `27296`，创建于 `2026-10-25T13:14:51.5445690+08:00`，Running/Auto/LocalSystem，八个映射：COM3、COM25、COM15、COM21、COM34、COM38、COM46、COM47。保存进程/监听、EXE/YAML/host key hash及只读映射/隧道快照。最终17:44:00采样与17:06:57基线逐项比较全部通过：正式PID/创建时间/路径/SCM状态、监听owner、八映射/波特率/connected、全部隧道和EXE/YAML/host key hash保持，原远端握手/TCP可达性一致。正式程序仍是原`f25ae8e`版本，本次没有上线自动发现。

服务器侧八个串口与10006/10022 SSH 握手成功，15037/18080 TCP可达；10001 TCP可连但无 SSH banner，这是验收前已有目标侧问题，不纳入新功能修复，也不把它报告为目标健康。

原始本地基线及回归日志：`/tmp/sg-discovery-preflight-20261028`。仓库案卷只归档经过核对的 JSON/日志/哈希，不归档 EXE、随机密码、私钥或正式 YAML。`final/after-serial-delete-readd.json` 的固定隔离测试密码另做脱敏，完整原始证据仍留本地输出目录；第二轮 `instance-check` 的 PS终端输出为CP936，保留`.raw-cp936.txt`原字节并生成UTF-8 JSON副本（原错误为“操作超时。”）。前后采样一致不证明全过程绝无瞬断；没有真实 COM 读写、真实拔插、桌面 toast、整机重启或正式部署验收。
