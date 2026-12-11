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
	stdout   io.Writer
	stderr   io.Writer
	p        *parsedArgs
}

func Run(argv []string, stdout, stderr io.Writer) int {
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

	d := &driver{json: jsonMode, stdout: stdout, stderr: stderr, p: p}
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
  exec <目标...> [--] <命令...>  执行命令并流式读取输出
  write <目标> <数据...>         向串口写入数据
  tail <目标> [--lines N]        读取最近 N 行（默认 200）
  log <目标>                     读取完整环形缓冲日志
  ssh <目标> [--user 用户] [-- <ssh 参数>]
                                 按 /api/mappings 的 ssh_port 连接设备

选项:
  --config 文件        指定配置文件
  --json               输出稳定 JSON 信封（多目标 exec 输出 NDJSON）
  --server 名称        指定 server
  --device 设备        指定 device（exec 可重复）
  --target 目标        指定 exec 目标（可重复，可用 server/device）
  --silence-timeout 秒 exec 静默超时（透传 server）
  --max-duration 秒    exec 最长执行时间（透传 server）
  --lines N            tail 行数
  --user 用户          ssh 用户名
  --timeout 秒         HTTP 请求超时（默认 30）
  -h, --help           显示帮助

退出码:
  0 成功  1 远端或业务失败  2 用法或配置错误  3 连接或超时  4 多目标部分失败
`)
}
