# API 热加载办公机隔离验收（2026-10-22）

## 范围与结论

工作区 `serialgateway`，分支 `feat/api-hotload`；构建基于 `3a800af` 加当时未提交的热加载实现。办公机 `DESKTOP-QMBUFN7`，通过既有 `office-pc` 系统 SSH 通道部署测试 EXE 到独立用户 Temp，不覆盖生产程序/配置、不调用 restart 或远端 holder cleanup。

成功复验结论：Windows 热加载/PUT 测试重复 3 次通过；TCP reverse、local_forward、serial_ssh 本地 relay 测试证明追加资源后原**测试**连接可继续通信；另运行独立网关验证 JSON/YAML 新增、幂等、拒绝旧波特率修改、SSH banner 及不写 YAML。没有打开真实 COM 或验证 Windows 桌面 toast。

原网关 PID `30160`，创建时间相同，监听 `2203/2215/2221/2225/2234/2238/18080/19825` 在前后快照一致；COM3/COM25 的采样连接状态仍为 true。原服务器侧转发末次探测可达。测试 PID 最终退出；**这些是采样证据，不证明生产链路全过程绝无瞬断**。

可复用方法见 [[../../../.claude/skills/SerialGateway-debug/references/api-hotload.md]]；通用 PowerShell 判定见 [[/home/yicong.wu/.claude/skills/serialgateway/references/ssh-office-pwsh.md]]。此目录保存一次性案卷，不放进技能库。

## 实验时间轴

| 步骤 | 动作与产物 | 结论 |
|---|---|---|
| 构建/传输 | Windows gateway EXE 和 HTTP `.test.exe`；本地 SHA256 与办公机 `Get-FileHash` 一致 | 上传完整，生产部署未覆盖 |
| 参数绑定失败 | runner 字符串数组传 `'-TestDir'`；见 `source/parameter-binding.raw.log`，完整 rc=1 | 脚本参数绑定未通过；随后只读核无测试进程、无测试结果文件，才修正位置参数 |
| 第一次测试执行 | 位置参数调用；测试 stdout 全部 PASS，但外层 `WaitForExit + Refresh` 得到空 ExitCode | 外层 summary 报失败、rc=1；不能将测试 PASS 等同于整体验收通过；见 `attempt-exitcode/` |
| 成功复验 | 新 `run2` 目录，改为 `Start-Process -Wait -PassThru` 并立即读取退出码 | runner 完整 rc=0，业务 summary 成功；见 `success/` |
| 最终核验 | 只读查原 PID/创建时间/监听、测试目录下活进程及服务器原转发 | 原身份/监听保持，测试活进程为空；详见快照、末次探测及记录限制 |

## 证据索引

- [[success/summary.json]]：成功复验的原进程/监听保持、业务结果与清理结果。
- [[success/tests.stdout.log]]：10 个热加载/PUT 测试重复 3 次，最终 PASS；含三个隧道 E2E。
- [[success/before.json]] / [[success/after.json]]：原 gateway、ssh/tssh、ADB 进程和监听/映射的前后快照。
- [[success/test-instance.json]] / [[success/isolated-gateway.log]]：测试 PID `36960`、HTTP `8697`，只监听的 COM6498/6499 对应 SSH `8698/8699`；这些是一次性值，不供下次复用。
- [[attempt-exitcode/summary.json]] / [[attempt-exitcode/tests.stdout.log]]：退出码获取失败与测试自身 PASS 的对照。
- [[source/serialgateway-original-server-probes.json]] / [[source/serialgateway-original-server-after.json]]：原远端端口两次可达性采样及末次 mappings；前一采样不应称作全流程开始前基线。
- [[source/serialgateway-hotload-office-test.ps1]]：成功复验时使用的临时脚本快照；仅作案卷，后续复用维护版 skill 脚本。
- [[source/success-runner.raw.log]]、三个 `.rc`：保留完整退出状态。部分终端 raw log 为原编码，未为可读性覆盖原字节。
- [[manifest.json]]：从 `/tmp` 复制的文件来源、大小和 SHA256；全部按原字节归档。

## 构建产物身份

未归档 EXE 或任何私钥。现场两端核对的 SHA256：

| 产物 | SHA256 |
|---|---|
| serial-gateway-hotload-test.exe | `6d829bf0046d0aedef073496f91bc41f0a95434f28e71e0e1f6e32459738a302` |
| serialgateway-hotload-http.test.exe | `0752e0adb3cdfa1423d268939b455b67dc3021681139c853dfd03abe8eca70d7` |

## 现场保留与限制

办公机测试目录为 `%TEMP%\serialgateway-hotload-20261022-f76391e1`（成功复验在其 `run2`）。记录的最终核查表明本次测试进程已停止；该目录可能仍有测试 EXE、日志、测试 host key。再次清理须先查目标及进程归属，不能按旧 PID 盲杀。此归档阶段没有再连办公机、没有重新运行测试服务。维护版脚本只做离线 mock（6 项）及 Bash 语法、PS5 BOM/静态护栏检查；本机无 PowerShell 解析器，不能把这些检查称作新脚本 Windows 实机验收。

成功轮未下载独立网关完整 stderr 或 HTTP test stderr，不能据缺文件宣称没有 stderr。末次 PID/监听/无测试进程的核查来自当时工具结果；并非所有结果都有独立原始 JSON 文件，故不补造证据。

本目录位于项目 Git 工作区，但尚未提交；建议随项目验收文档提交或单独备份。`/tmp` 和办公机用户 Temp 会被清理，不作为长期证据保存。
