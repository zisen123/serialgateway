# 2026-10-22 串口和隧道删除：办公机隔离验收

## 范围

用户要求串口也支持删除，完成代码提交并在办公机测试，保持当前进程不受影响。本轮仅在独立 Windows Temp 目录部署测试 EXE，不替换生产程序、不重启 SCM、不打开真实 COM、不修改生产 YAML 或映射。

## 实现契约

- `DELETE /api/mappings/{device}`：关闭该串口 SSH/会话/录制器，移除内存端口配置，局部撤销所有 `serial_ssh` 的对应远端监听和连接；共享子连接其他转发不重连。
- `DELETE /api/tunnels/{name}`：停止指定逻辑隧道全部子连接并禁用内存项，保留本地串口映射。
- 两者不改启动 YAML；空 JSON 不复活，显式重添或重读 YAML 可恢复。删除后的名称/端口可复用。
- 远端取消拒绝/超时不误报成功，保留可重试状态及失败端口预留；部分成功反映实际 child ownership。

## 验收

本地 `go test -race ./...` 通过；HTTP 串口/隧道删除重复20次、隧道/串口会话/录制器生命周期重复10次通过；改动包 vet 与隔离封装6项离线契约测试通过。

Windows 使用维护入口：

```bash
bash .claude/skills/SerialGateway-debug/scripts/office-hotload-test.sh \
  --output /tmp/sg-delete-office-retest-20261022-f76391e1 --count 3
```

- HTTP测试程序20项指定测试各3次，通过真实本地SSH relay验证共享连接保持、局部/全逻辑删除、远端释放、转义名称、重添、YAML恢复。
- 独立网关smoke验证JSON/YAML新增、SSH banner、幂等、串口DELETE、端口释放、另一映射保持、404、内存配置移除、YAML hash不变和重添。
- Windows额外服务生命周期及隧道取消拒绝/超时/并发测试各重复3次、完整退出码均0。
- `evidence/summary.json` 的上传hash、fixture覆盖、smoke、生产PID/监听保持与测试清理全部为true。测试只用高COM编号，映射connected=false。

生产服务前后仍为PID10168、同创建时间、Session0、Running；映射排序后比较一致，COM3/COM25连接状态保持。服务器侧原反向端口和SSH banner仍可达。前后采样只证明采样时状态一致，不宣称全过程零瞬断。

## 证据与版本

- 远端保留目录：`C:\Users\yicong.wu\AppData\Local\Temp\serialgateway-hotload.No5bU1UV`。
- 完整本地结果：`/tmp/sg-delete-office-retest-20261022-f76391e1`。
- 仓库仅归档 JSON 和测试 stdout，不归档 EXE、私钥或生产配置。构建文件hash见独立目录 `bundle/SHA256SUMS` 和下载 `evidence/hashes.json`；测试基于本分支待提交源码，最终提交ID以git历史为准。

首次维护脚本运行的20项fixture也通过，但smoke在“隔离初始配置不符”终止：PowerShell `@($null).Count` 为1，JSON空slice为null，不是网关资源启动失败。完整失败记录留 `/tmp/sg-delete-office-20261022-f76391e1`；修正按非null元素计数后在新目录重验，明确exit0。首次测试也清理成功、生产状态保持。

## 未做

没有替换办公机生产服务；生产版尚不具备本轮完整删除语义。未测真实COM读写、桌面toast或整机重启后的自启。
