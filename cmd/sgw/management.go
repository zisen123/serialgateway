package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
)

// managementRequest preserves the distinction between an empty body and {}.
func managementRequest(c *ServerClient, method, path string, body []byte) ([]byte, *CLIError) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, c.endpoint(path, nil), reader)
	if err != nil {
		return nil, usageError("构造请求失败: "+err.Error(), "")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.read(req)
}

func managementJSON(body []byte, endpoint string) (json.RawMessage, *CLIError) {
	if !json.Valid(body) {
		return nil, remoteError("解析 "+endpoint+" 响应失败: 不是有效 JSON", "确认 server 版本")
	}
	return json.RawMessage(body), nil
}

func (d *driver) cmdReload(args []string) int {
	if len(args) > 0 {
		return d.fail(usageError("reload 不接受位置参数", "示例: sgw reload --server office [--file PATH | --data JSON]"))
	}
	files, values := d.p.flags("file"), d.p.flags("data")
	if len(files) > 1 || len(values) > 1 || (len(files) > 0 && len(values) > 0) {
		return d.fail(usageError("--file 与 --data 互斥且各只能指定一次", "不指定时重读服务端启动 YAML"))
	}
	srv, cerr := d.resolver.ResolveServerOnly("")
	if cerr != nil {
		return d.fail(cerr)
	}
	var body []byte
	if len(files) > 0 {
		var err error
		if files[0] == "-" {
			if d.stdin == nil {
				return d.failTarget(usageError("标准输入不可用", "请提供 --file 路径或 --data JSON"), srv.Name, "", srv.Name)
			}
			body, err = io.ReadAll(d.stdin)
		} else {
			body, err = os.ReadFile(files[0])
		}
		if err != nil {
			return d.failTarget(usageError("读取 reload 数据失败: "+err.Error(), "检查 --file 路径或标准输入"), srv.Name, "", srv.Name)
		}
	} else if len(values) > 0 {
		body = []byte(values[0])
	}
	if len(files) > 0 || len(values) > 0 {
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
			return d.failTarget(usageError("reload 数据必须是单个 JSON 对象", "空请求体重读 YAML；{} 是空增量"), srv.Name, "", srv.Name)
		}
	}
	client := newServerClient(*srv, d.httpTimeout())
	response, cerr := managementRequest(client, http.MethodPost, "/api/reload", body)
	if cerr != nil {
		return d.failTarget(cerr, srv.Name, "", srv.Name)
	}
	raw, cerr := managementJSON(response, "/api/reload")
	if cerr != nil {
		return d.failTarget(cerr, srv.Name, "", srv.Name)
	}
	if d.json {
		return d.success(srv.Name, "", srv.Name, raw)
	}
	var result struct {
		PortsAdded   []string `json:"ports_added"`
		TunnelsAdded []string `json:"tunnels_added"`
		State        string   `json:"state"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return d.failTarget(remoteError("解析 /api/reload 响应失败: "+err.Error(), "确认 server 版本"), srv.Name, "", srv.Name)
	}
	fmt.Fprintf(d.stdout, "ports_added: %s\ntunnels_added: %s\nstate: %s\naccepted 仅表示后台请求已登记，不表示隧道已连接；可用 sgw tunnels 查看状态。\n", strings.Join(result.PortsAdded, ", "), strings.Join(result.TunnelsAdded, ", "), result.State)
	return ExitOK
}

func (d *driver) cmdMapping(args []string) int {
	if len(args) < 1 || len(args) > 2 || (args[0] != "add" && args[0] != "rm") {
		return d.fail(usageError("mapping 需要 add 或 rm 和一个目标", "示例: sgw mapping add office/COM3；sgw mapping rm office/COM3 --yes"))
	}
	raw := ""
	if len(args) == 2 {
		raw = args[1]
	}
	target, cerr := d.resolver.Resolve(raw)
	if cerr != nil {
		return d.fail(cerr)
	}
	if args[0] == "add" {
		return d.mappingAdd(target)
	}
	return d.mappingRemove(target)
}

func (d *driver) mappingAdd(target *Target) int {
	baudArgs := d.p.flags("baudrate")
	if len(baudArgs) > 1 || (len(baudArgs) > 0 && strings.TrimSpace(baudArgs[0]) == "") {
		return d.failTarget(usageError("--baudrate 需要一个正整数", ""), target.Server.Name, target.Device, target.Label())
	}
	if d.p.bool("temporary") && len(baudArgs) > 0 {
		return d.failTarget(usageError("--temporary 与 --baudrate 互斥", "临时映射使用服务端默认速率且不自动录制"), target.Server.Name, target.Device, target.Label())
	}
	baud, cerr := d.intFlag("baudrate", 0)
	if cerr != nil {
		return d.failTarget(cerr, target.Server.Name, target.Device, target.Label())
	}
	client := newServerClient(target.Server, d.httpTimeout())
	if d.p.bool("temporary") {
		response, cerr := client.postJSON(context.Background(), "/api/mappings", map[string]any{"device": target.Device})
		if cerr != nil {
			return d.failTarget(cerr, target.Server.Name, target.Device, target.Label())
		}
		raw, cerr := managementJSON(response, "/api/mappings")
		if cerr != nil {
			return d.failTarget(cerr, target.Server.Name, target.Device, target.Label())
		}
		if d.json {
			return d.success(target.Server.Name, target.Device, target.Label(), raw)
		}
		var result struct {
			SSHPort int `json:"ssh_port"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return d.failTarget(remoteError("解析映射响应失败: "+err.Error(), "映射可能已创建，请查询 mappings"), target.Server.Name, target.Device, target.Label())
		}
		fmt.Fprintf(d.stdout, "%s ssh_port=%d（临时映射，不自动录制）\n", target.Label(), result.SSHPort)
		return ExitOK
	}
	port := map[string]any{"device": target.Device}
	if len(baudArgs) > 0 {
		port["baudrate"] = baud
	}
	response, cerr := client.postJSON(context.Background(), "/api/reload", map[string]any{"ports": []any{port}})
	if cerr != nil {
		return d.failTarget(cerr, target.Server.Name, target.Device, target.Label())
	}
	reloadRaw, cerr := managementJSON(response, "/api/reload")
	if cerr != nil {
		return d.failTarget(cerr, target.Server.Name, target.Device, target.Label())
	}
	mapping, lookupErr := client.get(context.Background(), "/api/mappings/"+url.PathEscape(target.Device), nil)
	var mappingRaw json.RawMessage
	var item struct {
		SerialPort string `json:"serial_port"`
		SSHPort    int    `json:"ssh_port"`
	}
	if lookupErr == nil {
		if err := json.Unmarshal(mapping, &item); err != nil || item.SerialPort != target.Device || item.SSHPort <= 0 {
			lookupErr = remoteError("映射详情响应无效", "请查询 mappings 核实")
		} else {
			mappingRaw = json.RawMessage(mapping)
		}
	}
	if lookupErr != nil {
		fmt.Fprintf(d.stderr, "sgw: 热加载已接受，但获取 ssh_port 失败: %s；请查询 mappings 核实。\n", lookupErr.Message)
	}
	if d.json {
		return d.success(target.Server.Name, target.Device, target.Label(), map[string]any{"reload": reloadRaw, "mapping": mappingRaw})
	}
	if lookupErr == nil {
		fmt.Fprintf(d.stdout, "%s ssh_port=%d（热加载已接受，隧道连接状态需另行确认）\n", target.Label(), item.SSHPort)
	} else {
		fmt.Fprintf(d.stdout, "%s 热加载已接受，ssh_port 未知（隧道连接状态需另行确认）\n", target.Label())
	}
	return ExitOK
}

const mappingRemoveWarning = "将停止该串口的 SSH 和物理串口会话、关闭录制器并保留历史日志，移除内存端口配置，撤销所有 serial_ssh 中该串口的转发和连接；其他串口与独立 TCP 隧道不受影响。自动发现本次运行将抑制重添；不修改启动 YAML，重读 YAML 或重启可能恢复。远端撤销失败可能仅部分完成，可再次删除清理。"
const tunnelRemoveWarning = "将停止该逻辑隧道的全部子连接与转发，断开现有连接并释放监听；其他隧道和本地串口映射不受影响。不修改启动 YAML，重读 YAML 或重启可能恢复；删除当前管理通道可能中断响应。"

func (d *driver) mappingRemove(target *Target) int {
	if !d.p.bool("yes") {
		return d.failTarget(usageError("删除映射需要 --yes", mappingRemoveWarning), target.Server.Name, target.Device, target.Label())
	}
	fmt.Fprintln(d.stderr, "sgw: "+mappingRemoveWarning)
	client := newServerClient(target.Server, d.httpTimeout())
	response, cerr := managementRequest(client, http.MethodDelete, "/api/mappings/"+url.PathEscape(target.Device), nil)
	if cerr != nil {
		return d.failTarget(cerr, target.Server.Name, target.Device, target.Label())
	}
	raw, cerr := managementJSON(response, "/api/mappings")
	if cerr != nil {
		return d.failTarget(cerr, target.Server.Name, target.Device, target.Label())
	}
	if d.json {
		return d.success(target.Server.Name, target.Device, target.Label(), raw)
	}
	fmt.Fprintf(d.stdout, "%s 已删除\n", target.Label())
	return ExitOK
}

func (d *driver) cmdTunnels(args []string) int {
	if len(args) > 1 {
		return d.fail(usageError("tunnels 最多接受一个 server", "示例: sgw tunnels --server office"))
	}
	name := ""
	if len(args) == 1 {
		name = args[0]
	}
	srv, cerr := d.resolver.ResolveServerOnly(name)
	if cerr != nil {
		return d.fail(cerr)
	}
	client := newServerClient(*srv, d.httpTimeout())
	response, cerr := client.get(context.Background(), "/api/tunnels", nil)
	if cerr != nil {
		return d.failTarget(cerr, srv.Name, "", srv.Name)
	}
	raw, cerr := managementJSON(response, "/api/tunnels")
	if cerr != nil {
		return d.failTarget(cerr, srv.Name, "", srv.Name)
	}
	if d.json {
		return d.success(srv.Name, "", srv.Name, raw)
	}
	var result struct {
		Tunnels []struct {
			Name        string `json:"name"`
			Kind        string `json:"kind"`
			State       string `json:"state"`
			BindAddress string `json:"bind_address"`
			LocalPort   int    `json:"local_port"`
			Forwards    []struct {
				Label      string `json:"label"`
				RemotePort int    `json:"remote_port"`
				TargetHost string `json:"target_host"`
				TargetPort int    `json:"target_port"`
			} `json:"forwards"`
		} `json:"tunnels"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return d.failTarget(remoteError("解析 /api/tunnels 响应失败: "+err.Error(), "确认 server 版本"), srv.Name, "", srv.Name)
	}
	tw := tabwriter.NewWriter(d.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tKIND\tSTATE\tFORWARDS")
	for _, t := range result.Tunnels {
		forwards := make([]string, 0, len(t.Forwards))
		for _, f := range t.Forwards {
			var text string
			if t.Kind == "local_forward" {
				text = fmt.Sprintf("%s:%d → %s:%d", t.BindAddress, t.LocalPort, f.TargetHost, f.TargetPort)
			} else {
				text = fmt.Sprintf("%s:%d → %s:%d", t.BindAddress, f.RemotePort, f.TargetHost, f.TargetPort)
			}
			if f.Label != "" {
				text = f.Label + " " + text
			}
			forwards = append(forwards, text)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", t.Name, t.Kind, t.State, strings.Join(forwards, ", "))
	}
	_ = tw.Flush()
	return ExitOK
}

func (d *driver) cmdTunnel(args []string) int {
	if len(args) != 2 || args[0] != "rm" || strings.TrimSpace(args[1]) == "" {
		return d.fail(usageError("tunnel 需要 rm 和隧道名称", "示例: sgw tunnel rm NAME --server office --yes"))
	}
	srv, cerr := d.resolver.ResolveServerOnly("")
	if cerr != nil {
		return d.fail(cerr)
	}
	if !d.p.bool("yes") {
		return d.failTarget(usageError("删除隧道需要 --yes", tunnelRemoveWarning), srv.Name, "", srv.Name)
	}
	fmt.Fprintln(d.stderr, "sgw: "+tunnelRemoveWarning)
	client := newServerClient(*srv, d.httpTimeout())
	response, cerr := managementRequest(client, http.MethodDelete, "/api/tunnels/"+url.PathEscape(args[1]), nil)
	if cerr != nil {
		if cerr.Code == ExitConnect {
			cerr.Hint = "隧道可能已删除且管理连接中断；请通过其他管理通道运行 sgw tunnels 核实"
		}
		return d.failTarget(cerr, srv.Name, "", srv.Name)
	}
	raw, cerr := managementJSON(response, "/api/tunnels")
	if cerr != nil {
		return d.failTarget(cerr, srv.Name, "", srv.Name)
	}
	if d.json {
		return d.success(srv.Name, "", srv.Name, raw)
	}
	fmt.Fprintf(d.stdout, "隧道 %s 已删除\n", args[1])
	return ExitOK
}
