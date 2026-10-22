# 工作站到办公机：SSH 通道稳定性比较

## 通道和信任边界

- `office-pc`：工作站内网直连办公机系统 OpenSSH；路由最短，不依赖 SerialGateway/隧道监督器。
- SerialGateway 系统反向隧道：工作站 `127.0.0.1:10006` → 办公机 `127.0.0.1:22`；依赖已注册 SCM 服务及上游 SSH 链路。
- `office-pc-system-tunnel`：工作站 `127.0.0.1:12223` → 同一办公机系统 SSH；独立监督器，不依赖网关服务，但用户 Startup 自启的覆盖范围不同于 SCM。
- `office-pc-desktop` 是另一桌面服务，不能因系统通道失败自动回退。仅系统 SSH 只读比较不测试桌面通道。

实际端点随配置变化，先 `ssh -G`。通过别的入口连接同一系统 sshd 时，使用 `HostKeyAlias=172.25.86.204` 复用已信任系统公钥、StrictHostKeyChecking=yes、UpdateHostKeys=no；不通过 keyscan/忽略主机校验让对比“成功”。

## 本轮建议与调用

日常默认 `ssh office-pc`。需要绕过办公机入站直连路径时，备用命令保持同一用户/密钥/可信主机身份：

```bash
ssh -o Hostname=127.0.0.1 -p 10006 -o HostKeyAlias=172.25.86.204 office-pc
```

独立通道为 `ssh office-pc-system-tunnel`，不依赖 SerialGateway，但没有本轮实测优势。三条路径共享同一办公机 sshd；短批任务错峰并限制并发，不通过改网络或切桌面规避 MaxStartups。

## 比较方法

1. 对同一目标做 SSH banner 延迟、重复登录/简单只读命令、无输出长会话（keepalive关/开）、定时输出长会话、只读下载+hash验证。
2. 每次独立连接，关闭复用，保持用户名/身份密钥/算法和超时一致，保存stdout/stderr/完整rc。对登录和吞吐的秒级差异，不把波动当稳定性排名。
3. 控制同时未认证连接数；三种路径最后都进入同一sshd，共享MaxStartups。先低并发，再单独研究并发边界。
4. 失败阶段分开：无banner/kex拒绝、认证失败、会话已建后断流、命令超时、正常退出。记录本轮事件，不仅比较exit code。
5. 首选依据包括链路依赖层数和自启方式；短期都通过时推荐直连为日常默认，网关隧道备用。不擅自改alias或监督器。

## 2026-10-22 观测

三条系统入口都核实进入同一 `DESKTOP-QMBUFN7`、用户 `yicong.wu`、Session 0。

首轮每通道20次banner与20次短登录均成功；短命令中位：直连1.146s、网关1.141s、独立1.156s。读取同一12,340,736字节EXE各两次，SHA256一致；约4.0–4.5MiB/s（包含连接开销）。直连ping10次0%丢包，平均2.318ms。

首轮同时启动多个banner/登录/长连接测试，独立通道三次长测试在0.08s内kex前被关闭，尚未执行命令。办公机OpenSSH同一16:49:31事件明确 `exited MaxStartups throttling ... 3 connections dropped` 和 `drop connection #10 ... past MaxStartups`。这证明本轮拒绝属于集中建连限制，不能将其算作180秒空闲断流或独立隧道质量差。

随后顺序轮询每通道10次短登录均成功；中位直连1.091s、网关1.087s、独立1.132s。错峰启动三条180秒无输出、关闭客户端keepalive的会话，全都完整exit0并返回BEGIN/END。直连/网关首轮90秒空闲（keepalive开/关）及90秒定时输出也完整通过；独立通道低并发90秒定时输出复测完整exit0，18条tick和结束标记齐全。长期稳定性仍须多时段采样；本轮成功不能证明旧间歇Broken pipe根因已消失。

原始结果保存在工作站 `/tmp/office-ssh-benchmark-20261022-vtg_va_9/result.json` 与低并发复测文件；不修改办公机服务、网络、sshd限制或SSH alias。
