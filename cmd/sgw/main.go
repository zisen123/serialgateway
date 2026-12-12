package main

import (
	"fmt"
	"io"
	"os"
)

func main() {
	os.Exit(Run(os.Args[1:], os.Stdout, os.Stderr))
}

var knownCommands = map[string]bool{
	"servers":  true,
	"ports":    true,
	"mappings": true,
	"reload":   true,
	"mapping":  true,
	"tunnels":  true,
	"tunnel":   true,
	"exec":     true,
	"write":    true,
	"tail":     true,
	"log":      true,
	"ssh":      true,
	"help":     true,
}

type driver struct {
	cfg      *Config
	resolver *Resolver
	json     bool
	stdin    io.Reader
	stdout   io.Writer
	stderr   io.Writer
	p        *parsedArgs
}

func Run(argv []string, stdout, stderr io.Writer) int {
	return runWithInput(argv, os.Stdin, stdout, stderr)
}

func runWithInput(argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	jsonMode := hasJSONFlag(argv)
	p, perr := parseArgs(argv)
	if perr != nil {
		return reportError(perr, jsonMode, stdout, stderr, "", "", "")
	}
	if p.bool("help") {
		printUsage(stdout)
		return ExitOK
	}
	if len(p.positionals) == 0 {
		printUsage(stderr)
		return ExitUsage
	}

	command := p.positionals[0]
	if command == "help" {
		printUsage(stdout)
		return ExitOK
	}
	if !knownCommands[command] {
		return reportError(
			usageError(fmt.Sprintf("未知命令 %q", command), "运行 sgw help 查看可用命令"),
			jsonMode, stdout, stderr, "", "", "",
		)
	}

	d := &driver{json: jsonMode, stdin: stdin, stdout: stdout, stderr: stderr, p: p}
	if err := d.validateFlags(command); err != nil {
		return d.fail(err)
	}

	cfg, err := loadConfig(p.flag("config"), os.Getenv("SGW_CONFIG"))
	if err != nil {
		return d.fail(configError(err.Error(), "检查配置文件；可用 --config 或 SGW_CONFIG 指定"))
	}
	d.cfg = cfg
	d.resolver = newResolver(cfg, p.flag("server"), p.flag("device"))

	args := p.positionals[1:]
	switch command {
	case "servers":
		return d.cmdServers(args)
	case "ports":
		return d.cmdPorts(args)
	case "mappings":
		return d.cmdMappings(args)
	case "reload":
		return d.cmdReload(args)
	case "mapping":
		return d.cmdMapping(args)
	case "tunnels":
		return d.cmdTunnels(args)
	case "tunnel":
		return d.cmdTunnel(args)
	case "exec":
		return d.cmdExec(args)
	case "write":
		return d.cmdWrite(args)
	case "tail":
		return d.cmdTail(args)
	case "log":
		return d.cmdLog(args)
	case "ssh":
		return d.cmdSSH(args)
	}
	return d.fail(usageError("未知命令 "+command, "运行 sgw help 查看可用命令"))
}

func (d *driver) validateFlags(command string) *CLIError {
	if d.p.sawDD && (command == "reload" || command == "mapping" || command == "tunnels" || command == "tunnel") {
		return usageError("管理命令不接受 -- 后的参数", "运行 sgw help 查看用法")
	}
	subcommand := ""
	if len(d.p.positionals) > 1 {
		subcommand = d.p.positionals[1]
	}
	for _, rule := range []struct {
		name    string
		allowed bool
	}{
		{"file", command == "reload"},
		{"data", command == "reload"},
		{"baudrate", command == "mapping" && subcommand == "add"},
		{"temporary", command == "mapping" && subcommand == "add"},
		{"yes", (command == "mapping" || command == "tunnel") && subcommand == "rm"},
		{"show-buffer", command == "write"},
		{"escapes", command == "write"},
		{"newline", command == "write"},
		{"log", command == "ssh"},
		{"duration", command == "ssh"},
		{"expect", command == "ssh"},
		{"known-hosts", command == "ssh"},
		{"expected-host-key", command == "ssh"},
		{"password-env", command == "ssh"},
		{"send-spaces", command == "ssh"},
		{"ready-marker", command == "ssh"},
	} {
		_, boolPresent := d.p.boolFlags[rule.name]
		if (boolPresent || len(d.p.flags(rule.name)) > 0) && !rule.allowed {
			return usageError("--"+rule.name+" 不适用于此命令", "运行 sgw help 查看用法")
		}
	}
	if command != "exec" {
		if len(d.p.flags("target")) > 0 {
			return usageError("--target 仅用于 exec", "其它命令用位置参数或 --device 指定目标")
		}
		if len(d.p.flags("device")) > 1 {
			return usageError("只有 exec 支持多个 --device", "")
		}
	}
	if len(d.p.flags("target")) > 0 && len(d.p.flags("device")) > 0 {
		return usageError("--target 与 --device 不能同时使用", "")
	}
	if _, err := d.floatFlag("silence-timeout"); err != nil {
		return err
	}
	if _, err := d.floatFlag("max-duration"); err != nil {
		return err
	}
	if _, err := d.floatFlag("timeout"); err != nil {
		return err
	}
	if d.flag("lines") != "" {
		if _, err := d.intFlag("lines", 0); err != nil {
			return err
		}
	}
	return nil
}

func (d *driver) flag(name string) string { return d.p.flag(name) }

func (d *driver) success(server, device, target string, data any) int {
	if d.json {
		writeJSONLine(d.stdout, Envelope{OK: true, Server: server, Device: device, Target: target, Data: data})
	}
	return ExitOK
}

func (d *driver) fail(err *CLIError) int {
	return reportError(err, d.json, d.stdout, d.stderr, "", "", "")
}

func (d *driver) failTarget(err *CLIError, server, device, target string) int {
	return reportError(err, d.json, d.stdout, d.stderr, server, device, target)
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `sgw - SerialGateway 客户端

用法:
  sgw [--config 文件] [--json] <命令> [参数]

配置:
  默认读取 ~/.config/sgw/config.yaml（Windows: %APPDATA%\sgw\config.yaml）
  可用 --config 文件 或环境变量 SGW_CONFIG 覆盖；SGW_CONFIG 会覆盖默认配置。

目标形式:
  server/device     例如 office/COM3
  alias             配置中 aliases 定义的短名
  device            例如 COM3（需要只有一台 server 或有 default）

命令:
  servers                        列出已配置的 server
  ports [目标]                   GET /api/ports
  mappings [目标]                GET /api/mappings
  reload [--server 名称] [--file 路径|- | --data JSON]
                                 增量加载；不指定数据时重读启动 YAML
  mapping add <目标> [--baudrate N | --temporary]
                                 添加映射（临时映射不自动录制）
  mapping rm <目标> --yes        删除映射及其串口转发
  tunnels [目标] [--server 名称] 列出单台 server 的隧道
  tunnel rm <名称> --yes         删除指定隧道，可能断开管理连接
  exec <目标...> [--] <命令...>  执行命令并流式读取输出
  write <目标> [--] <数据...>    原样写入数据，不默认添加换行；命令输出请用 exec
  tail <目标> [--lines N]        读取最近 N 行（默认 200）
  log <目标>                     读取完整环形缓冲日志
  ssh <目标> [--user 用户] [-- <ssh 参数>]
                                 按 /api/mappings 的 ssh_port 用系统 ssh 连接
  ssh <目标> [--user 用户] [--log 文件] [--duration 秒] [--expect 正则]
      [--known-hosts 文件] [--expected-host-key SHA256:...] [--password-env 变量]
      [--send-spaces] [--ready-marker[=文本]]
                                 指定高级选项后使用内建 SSH，不透传 ssh 参数

选项:
  --config 文件        指定配置文件
  --json               输出稳定 JSON 信封（多目标 exec 输出 NDJSON）
  --server 名称        指定 server
  --device 设备        指定 device（exec 可重复）
  --target 目标        指定 exec 目标（可重复，可用 server/device）
  --silence-timeout 秒 exec 静默超时（透传 server）
  --max-duration 秒    exec 最长执行时间（透传 server）
  --lines N            tail 行数
  --user 用户          ssh 用户名（内建 SSH 默认 root）
  --log 文件           ssh 原始字节日志，拒绝覆盖；加 --duration 可定时退出
  --duration 秒        ssh 只读采集时长（可用小数）
  --expect 正则        ssh 只读，匹配即退出；未指定时长则最多等待 30 秒
  --known-hosts 文件   ssh 主机密钥文件（默认 ~/.ssh/known_hosts）
  --expected-host-key SHA256:...  ssh 只信任指定指纹，优先于 known_hosts
  --password-env 变量  内建 SSH 从指定环境变量读取密码
  --send-spaces        ssh 每 3ms 发 32 个空格截停 bootdelay=0，不读标准输入；
                       未指定 --duration/--expect 时采集 10 秒
  --ready-marker[=文本] shell 建立后向 stderr 打印就绪标记（默认 READY），
                       看到后再复位/上电
  --timeout 秒         HTTP 请求与内建 SSH 建连超时（默认 30）
  --file 路径|-        reload 使用 JSON 对象文件；- 显式读取标准输入
  --data JSON          reload 使用 JSON 对象，与 --file 互斥
  --baudrate N         mapping add 的串口速率；省略时用服务端默认值
  --temporary          创建不自动录制的临时映射，与 --baudrate 互斥
  --yes                确认删除映射或隧道（不修改启动 YAML）
  --show-buffer        write 后显示可能含历史数据的服务端缓冲区快照
  --escapes            write 解析 \n \r \t \\ \xHH；结果必须是合法 UTF-8
  --newline            write 追加一个换行符（即使数据末尾已有换行）
  -h, --help           显示帮助

退出码:
  0 成功  1 远端或业务失败  2 用法或配置错误  3 连接或超时  4 多目标部分失败
`)
}
