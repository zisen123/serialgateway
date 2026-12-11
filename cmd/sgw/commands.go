package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
	"unicode/utf8"
)

// ---- API payloads -------------------------------------------------------

type PortInfo struct {
	Device      string `json:"device"`
	Description string `json:"description"`
	HWID        string `json:"hwid"`
	Baudrate    int    `json:"baudrate"`
	SSHPort     int    `json:"ssh_port"`
	Status      string `json:"status"`
}

type MappingInfo struct {
	SerialPort  string `json:"serial_port"`
	SSHPort     int    `json:"ssh_port"`
	Baudrate    int    `json:"baudrate"`
	Connected   bool   `json:"connected"`
	Status      string `json:"status"`
	Connections int    `json:"connections"`
}

type LogRecord struct {
	Device  string `json:"device"`
	Format  string `json:"format"`
	Content string `json:"content"`
	Bytes   int    `json:"bytes"`
}

// runSSH is a variable so tests can intercept the system ssh invocation.
var runSSH = func(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd := exec.Command("ssh", args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

// ---- servers ------------------------------------------------------------

func (d *driver) cmdServers(args []string) int {
	if len(args) > 0 {
		return d.fail(usageError("servers 不接受位置参数", "示例: sgw servers --json"))
	}
	type serverRow struct {
		Name    string `json:"name"`
		URL     string `json:"url"`
		Default bool   `json:"default"`
	}
	rows := make([]serverRow, 0, len(d.cfg.Servers))
	for _, srv := range d.cfg.Servers {
		rows = append(rows, serverRow{Name: srv.Name, URL: srv.URL, Default: srv.Default})
	}
	if d.json {
		return d.success("", "", "", map[string]any{"servers": rows})
	}
	if len(rows) == 0 {
		fmt.Fprintln(d.stdout, "未配置任何 server；请创建 ~/.config/sgw/config.yaml 或用 --config 指定")
		return ExitOK
	}
	tw := tabwriter.NewWriter(d.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tURL\tDEFAULT")
	for _, row := range rows {
		mark := ""
		if row.Default {
			mark = "*"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", row.Name, row.URL, mark)
	}
	tw.Flush()
	return ExitOK
}

// ---- ports --------------------------------------------------------------

func (d *driver) cmdPorts(args []string) int {
	if len(args) > 1 {
		return d.fail(usageError("ports 最多接受一个目标", "示例: sgw ports office"))
	}
	raw := ""
	if len(args) == 1 {
		raw = args[0]
	}
	srv, cerr := d.resolver.ResolveServerOnly(raw)
	if cerr != nil {
		return d.fail(cerr)
	}
	client := newServerClient(*srv, d.httpTimeout())
	body, cerr := client.get(context.Background(), "/api/ports", nil)
	if cerr != nil {
		return d.failTarget(cerr, srv.Name, "", srv.Name)
	}
	var resp struct {
		Ports []PortInfo `json:"ports"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return d.failTarget(remoteError("解析 /api/ports 响应失败: "+err.Error(), "确认 server 版本"), srv.Name, "", srv.Name)
	}
	if resp.Ports == nil {
		resp.Ports = []PortInfo{}
	}
	if d.json {
		return d.success(srv.Name, "", srv.Name, map[string]any{"ports": resp.Ports})
	}
	tw := tabwriter.NewWriter(d.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "DEVICE\tSSH_PORT\tSTATUS\tBAUDRATE\tDESCRIPTION")
	for _, port := range resp.Ports {
		fmt.Fprintf(tw, "%s\t%d\t%s\t%d\t%s\n", port.Device, port.SSHPort, port.Status, port.Baudrate, port.Description)
	}
	tw.Flush()
	return ExitOK
}

// ---- mappings -----------------------------------------------------------

func (d *driver) cmdMappings(args []string) int {
	if len(args) > 1 {
		return d.fail(usageError("mappings 最多接受一个目标", "示例: sgw mappings office"))
	}
	raw := ""
	if len(args) == 1 {
		raw = args[0]
	}
	srv, cerr := d.resolver.ResolveServerOnly(raw)
	if cerr != nil {
		return d.fail(cerr)
	}
	client := newServerClient(*srv, d.httpTimeout())
	body, cerr := client.get(context.Background(), "/api/mappings", nil)
	if cerr != nil {
		return d.failTarget(cerr, srv.Name, "", srv.Name)
	}
	var resp struct {
		Mappings []MappingInfo `json:"mappings"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return d.failTarget(remoteError("解析 /api/mappings 响应失败: "+err.Error(), "确认 server 版本"), srv.Name, "", srv.Name)
	}
	if resp.Mappings == nil {
		resp.Mappings = []MappingInfo{}
	}
	if d.json {
		return d.success(srv.Name, "", srv.Name, map[string]any{"mappings": resp.Mappings})
	}
	tw := tabwriter.NewWriter(d.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "DEVICE\tSSH_PORT\tSTATUS\tCONNECTED\tBAUDRATE")
	for _, mapping := range resp.Mappings {
		fmt.Fprintf(tw, "%s\t%d\t%s\t%t\t%d\n", mapping.SerialPort, mapping.SSHPort, mapping.Status, mapping.Connected, mapping.Baudrate)
	}
	tw.Flush()
	return ExitOK
}

// ---- exec ---------------------------------------------------------------

type execOutcome struct {
	target *Target
	lines  []string
	reason string
	err    *CLIError
}

func (d *driver) cmdExec(args []string) int {
	silence, cerr := d.floatFlag("silence-timeout")
	if cerr != nil {
		return d.fail(cerr)
	}
	maxDuration, cerr := d.floatFlag("max-duration")
	if cerr != nil {
		return d.fail(cerr)
	}
	targets, cmdText, cerr := d.execPlan(args)
	if cerr != nil {
		return d.fail(cerr)
	}
	cmdText = ensureTrailingNewline(cmdText)

	ctx := context.Background()
	if maxDuration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration((maxDuration+30)*float64(time.Second)))
		defer cancel()
	}

	if len(targets) == 1 {
		target := targets[0]
		var emit func(string)
		if !d.json {
			emit = func(line string) { fmt.Fprintln(d.stdout, line) }
		}
		lines, reason, err := d.execOne(ctx, target, cmdText, silence, maxDuration, emit)
		if err != nil {
			return d.failTarget(err, target.Server.Name, target.Device, target.Label())
		}
		if d.json {
			return d.success(target.Server.Name, target.Device, target.Label(), map[string]any{
				"lines":  lines,
				"reason": reason,
			})
		}
		fmt.Fprintf(d.stderr, "sgw: %s finished (%s)\n", target.Label(), reason)
		return ExitOK
	}

	results := make([]execOutcome, len(targets))
	var wg sync.WaitGroup
	for i := range targets {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			lines, reason, err := d.execOne(ctx, targets[i], cmdText, silence, maxDuration, nil)
			results[i] = execOutcome{target: targets[i], lines: lines, reason: reason, err: err}
		}(i)
	}
	wg.Wait()

	failures := 0
	firstFailure := 0
	for _, result := range results {
		if result.err == nil {
			continue
		}
		failures++
		if firstFailure == 0 {
			firstFailure = result.err.Code
		}
	}

	if d.json {
		for _, result := range results {
			env := Envelope{
				OK:     result.err == nil,
				Server: result.target.Server.Name,
				Device: result.target.Device,
				Target: result.target.Label(),
			}
			if result.err != nil {
				env.Error = result.err
			} else {
				env.Data = map[string]any{"lines": result.lines, "reason": result.reason}
			}
			writeJSONLine(d.stdout, env)
		}
	} else {
		for _, result := range results {
			if result.err != nil {
				writeJSONLine(d.stdout, multiResultRecord{
					Server: result.target.Server.Name,
					Device: result.target.Device,
					OK:     false,
					Error:  result.err,
				})
				continue
			}
			for _, line := range result.lines {
				writeJSONLine(d.stdout, multiLineRecord{
					Server: result.target.Server.Name,
					Device: result.target.Device,
					Line:   line,
				})
			}
			writeJSONLine(d.stdout, multiResultRecord{
				Server: result.target.Server.Name,
				Device: result.target.Device,
				OK:     true,
				Reason: result.reason,
			})
		}
	}

	if failures == 0 {
		return ExitOK
	}
	if failures == len(results) {
		return firstFailure
	}
	return ExitPartial
}

type multiLineRecord struct {
	Server string `json:"server"`
	Device string `json:"device"`
	Line   string `json:"line"`
}

type multiResultRecord struct {
	Server string    `json:"server"`
	Device string    `json:"device"`
	OK     bool      `json:"ok"`
	Reason string    `json:"reason,omitempty"`
	Error  *CLIError `json:"error,omitempty"`
}

func (d *driver) execPlan(args []string) ([]*Target, string, *CLIError) {
	targetFlags := d.p.flags("target")
	devices := d.p.flags("device")

	var raws []string
	var cmdArgs []string
	switch {
	case d.p.sawDD:
		raws = args
		cmdArgs = d.p.dd
	case len(targetFlags) > 0 || len(devices) > 0:
		cmdArgs = args
	default:
		if len(args) < 2 {
			return nil, "", usageError(
				"exec 需要目标与命令",
				`示例: sgw exec office/COM3 "uname -a" 或 sgw exec COM3 -- "uname -a"`,
			)
		}
		raws = args[:1]
		cmdArgs = args[1:]
	}

	if (len(targetFlags) > 0 || len(devices) > 0) && len(raws) > 0 {
		return nil, "", usageError("位置目标与 --target/--device 不能同时使用", "只保留一种目标指定方式")
	}

	var targets []*Target
	switch {
	case len(targetFlags) > 0:
		for _, raw := range targetFlags {
			target, err := d.resolver.Resolve(raw)
			if err != nil {
				return nil, "", err
			}
			targets = append(targets, target)
		}
	case len(devices) > 0:
		for _, device := range devices {
			target, err := d.resolver.ResolveDevice(device)
			if err != nil {
				return nil, "", err
			}
			targets = append(targets, target)
		}
	default:
		for _, raw := range raws {
			target, err := d.resolver.Resolve(raw)
			if err != nil {
				return nil, "", err
			}
			targets = append(targets, target)
		}
	}
	if len(targets) == 0 {
		return nil, "", usageError("exec 需要至少一个目标", "示例: sgw exec COM3 -- \"uname -a\"")
	}

	cmdText := strings.Join(cmdArgs, " ")
	if strings.TrimSpace(cmdText) == "" {
		return nil, "", usageError("exec 需要命令文本", `示例: sgw exec COM3 -- "uname -a"`)
	}
	return targets, cmdText, nil
}

func (d *driver) execOne(ctx context.Context, target *Target, cmd string, silence, maxDuration float64, emit func(string)) ([]string, string, *CLIError) {
	query := url.Values{}
	query.Set("cmd", cmd)
	if silence > 0 {
		query.Set("silence_timeout", formatSeconds(silence))
	}
	if maxDuration > 0 {
		query.Set("max_duration", formatSeconds(maxDuration))
	}

	client := newServerClient(target.Server, 0)
	path := "/api/mappings/" + url.PathEscape(target.Device) + "/exec"
	resp, cerr := client.stream(ctx, path, query)
	if cerr != nil {
		return nil, "", cerr
	}
	defer resp.Body.Close()

	lines := []string{}
	reason, err := parseSSE(resp.Body, func(line string) error {
		lines = append(lines, line)
		if emit != nil {
			emit(line)
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", connectError("exec 超时或被取消: "+ctx.Err().Error(), "检查网络或调整 --max-duration")
		}
		return nil, "", remoteError("读取 exec 流失败: "+err.Error(), "确认 server 版本支持 SSE 输出")
	}
	return lines, reason, nil
}

func ensureTrailingNewline(text string) string {
	if strings.HasSuffix(text, "\n") {
		return text
	}
	return text + "\n"
}

func formatSeconds(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

// ---- write --------------------------------------------------------------

func (d *driver) cmdWrite(args []string) int {
	targetRaw, words := d.splitTargetWords(args)
	words = append(words, d.p.dd...)
	if len(words) == 0 {
		return d.fail(usageError("write 需要写入数据", "示例: sgw write COM3 reboot --newline"))
	}
	data := strings.Join(words, " ")
	if d.p.bool("escapes") {
		var err error
		data, err = decodeWriteEscapes(data)
		if err != nil {
			return d.fail(usageError("write 转义无效: "+err.Error(), "支持 \\n、\\r、\\t、\\\\ 和 \\xHH"))
		}
	}
	if d.p.bool("newline") {
		data += "\n"
	}
	if data == "" {
		return d.fail(usageError("write 需要写入数据", "可使用 --newline 写入换行符"))
	}
	// JSON 字符串不能无损传输无效 UTF-8，禁止将原始字节静默替换。
	if !utf8.ValidString(data) {
		return d.fail(usageError("write 数据不是有效 UTF-8", "\\xHH 必须组成合法 UTF-8 序列"))
	}
	target, cerr := d.resolver.Resolve(targetRaw)
	if cerr != nil {
		return d.fail(cerr)
	}

	client := newServerClient(target.Server, d.httpTimeout())
	path := "/api/mappings/" + url.PathEscape(target.Device) + "/write"
	body, cerr := client.postJSON(context.Background(), path, map[string]string{"data": data})
	if cerr != nil {
		return d.failTarget(cerr, target.Server.Name, target.Device, target.Label())
	}
	var resp struct {
		Sent   string `json:"sent"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return d.failTarget(remoteError("解析 write 响应失败: "+err.Error(), "确认 server 版本"), target.Server.Name, target.Device, target.Label())
	}
	if d.p.bool("show-buffer") {
		fmt.Fprintln(d.stderr, "sgw: 写入约 500ms 后的服务端最近 50 行缓冲区快照可能包含历史输出，不等于命令回显。")
	}
	if d.json {
		result := map[string]any{"sent": resp.Sent, "bytes": len(data)}
		if d.p.bool("show-buffer") {
			result["buffer_snapshot"] = resp.Output
		}
		return d.success(target.Server.Name, target.Device, target.Label(), result)
	}
	if d.p.bool("show-buffer") {
		writeText(d.stdout, resp.Output)
	} else {
		fmt.Fprintf(d.stdout, "已写入 %d 字节 → %s\n", len(data), target.Label())
		fmt.Fprintln(d.stderr, "需要命令输出请用 sgw exec")
	}
	return ExitOK
}

func decodeWriteEscapes(data string) (string, error) {
	var result strings.Builder
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			result.WriteByte(data[i])
			continue
		}
		i++
		if i >= len(data) {
			return "", fmt.Errorf("末尾反斜杠不完整")
		}
		switch data[i] {
		case 'n':
			result.WriteByte('\n')
		case 'r':
			result.WriteByte('\r')
		case 't':
			result.WriteByte('\t')
		case '\\':
			result.WriteByte('\\')
		case 'x':
			if i+2 >= len(data) {
				return "", fmt.Errorf("\\x 需要两个十六进制数字")
			}
			value, err := hex.DecodeString(data[i+1 : i+3])
			if err != nil {
				return "", fmt.Errorf("\\x 需要两个十六进制数字")
			}
			result.WriteByte(value[0])
			i += 2
		default:
			return "", fmt.Errorf("不支持的转义 \\%c", data[i])
		}
	}
	return result.String(), nil
}

// splitTargetWords returns a positional target (when --device is absent) and
// the remaining words.
func (d *driver) splitTargetWords(args []string) (string, []string) {
	if len(d.p.flags("device")) > 0 {
		return "", args
	}
	if len(args) == 0 {
		return "", nil
	}
	return args[0], args[1:]
}

// ---- tail ---------------------------------------------------------------

func (d *driver) cmdTail(args []string) int {
	if len(args) > 1 {
		return d.fail(usageError("tail 最多接受一个目标", "示例: sgw tail COM3 --lines 100"))
	}
	targetRaw := ""
	if len(args) == 1 {
		targetRaw = args[0]
	}
	lines, cerr := d.intFlag("lines", 200)
	if cerr != nil {
		return d.fail(cerr)
	}
	target, cerr := d.resolver.Resolve(targetRaw)
	if cerr != nil {
		return d.fail(cerr)
	}

	client := newServerClient(target.Server, d.httpTimeout())
	path := "/api/mappings/" + url.PathEscape(target.Device) + "/tail"
	body, cerr := client.get(context.Background(), path, url.Values{"lines": {strconv.Itoa(lines)}})
	if cerr != nil {
		return d.failTarget(cerr, target.Server.Name, target.Device, target.Label())
	}
	if d.json {
		return d.success(target.Server.Name, target.Device, target.Label(), map[string]any{
			"lines": splitLines(string(body)),
		})
	}
	writeText(d.stdout, string(body))
	return ExitOK
}

// ---- log ----------------------------------------------------------------

func (d *driver) cmdLog(args []string) int {
	if len(args) > 1 {
		return d.fail(usageError("log 最多接受一个目标", "示例: sgw log COM3"))
	}
	targetRaw := ""
	if len(args) == 1 {
		targetRaw = args[0]
	}
	target, cerr := d.resolver.Resolve(targetRaw)
	if cerr != nil {
		return d.fail(cerr)
	}

	client := newServerClient(target.Server, d.httpTimeout())
	path := "/api/mappings/" + url.PathEscape(target.Device) + "/log"
	body, cerr := client.get(context.Background(), path, url.Values{"format": {"text"}})
	if cerr != nil {
		return d.failTarget(cerr, target.Server.Name, target.Device, target.Label())
	}
	var record LogRecord
	if err := json.Unmarshal(body, &record); err != nil {
		return d.failTarget(remoteError("解析 log 响应失败: "+err.Error(), "确认 server 版本"), target.Server.Name, target.Device, target.Label())
	}
	if d.json {
		return d.success(target.Server.Name, target.Device, target.Label(), record)
	}
	writeText(d.stdout, record.Content)
	return ExitOK
}

// ---- ssh ----------------------------------------------------------------

func (d *driver) cmdSSH(args []string) int {
	targetRaw := ""
	extra := []string{}
	if len(args) > 0 {
		targetRaw = args[0]
		extra = append(extra, args[1:]...)
	}
	target, cerr := d.resolver.Resolve(targetRaw)
	if cerr != nil {
		return d.fail(cerr)
	}
	extra = append(extra, d.p.dd...)
	advanced, cerr := d.parseSSHOptions(extra)
	if cerr != nil {
		return d.fail(cerr)
	}

	client := newServerClient(target.Server, d.httpTimeout())
	body, cerr := client.get(context.Background(), "/api/mappings", nil)
	if cerr != nil {
		return d.failTarget(cerr, target.Server.Name, target.Device, target.Label())
	}
	var resp struct {
		Mappings []MappingInfo `json:"mappings"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return d.failTarget(remoteError("解析 /api/mappings 响应失败: "+err.Error(), "确认 server 版本"), target.Server.Name, target.Device, target.Label())
	}

	var found *MappingInfo
	for i := range resp.Mappings {
		if strings.EqualFold(resp.Mappings[i].SerialPort, target.Device) {
			found = &resp.Mappings[i]
			break
		}
	}
	if found == nil {
		return d.failTarget(
			remoteError(
				fmt.Sprintf("设备 %q 未在 server %q 上映射", target.Device, target.Server.Name),
				"运行 sgw mappings "+target.Server.Name+" 查看可用设备",
			),
			target.Server.Name, target.Device, target.Label(),
		)
	}
	if found.SSHPort <= 0 {
		return d.failTarget(
			remoteError(fmt.Sprintf("设备 %q 没有有效的 ssh_port", target.Device), "检查 server 的 ssh.base_port 配置"),
			target.Server.Name, target.Device, target.Label(),
		)
	}

	host := serverHost(target.Server.URL)
	if advanced != nil {
		cerr = d.runAdvancedSSH(host, found.SSHPort, advanced)
	} else {
		cerr = d.runSystemSSH(sshArgs(host, found.SSHPort, strings.TrimSpace(d.flag("user")), extra))
	}
	if cerr != nil {
		return d.failTarget(cerr, target.Server.Name, target.Device, target.Label())
	}
	return d.success(target.Server.Name, target.Device, target.Label(), map[string]any{
		"ssh_port": found.SSHPort,
		"host":     host,
	})
}

func (d *driver) runSystemSSH(args []string) *CLIError {
	err := runSSH(args, d.stdin, d.stdout, d.stderr)
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code := ExitRemote
		if exitErr.ExitCode() == 255 {
			code = ExitConnect
		}
		return newError(code, kindForCode(code), fmt.Sprintf("ssh 退出码 %d", exitErr.ExitCode()), "检查网络、端口与用户名")
	}
	return connectError("无法启动 ssh: "+err.Error(), "确认 ssh 客户端在 PATH 中")
}

func serverHost(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Hostname() == "" {
		return rawURL
	}
	return parsed.Hostname()
}

func sshArgs(host string, port int, user string, extra []string) []string {
	args := []string{"-p", strconv.Itoa(port)}
	target := host
	if user != "" {
		target = user + "@" + host
	}
	args = append(args, target)
	return append(args, extra...)
}

func kindForCode(code int) string {
	switch code {
	case ExitRemote:
		return "remote"
	case ExitUsage:
		return "usage"
	case ExitConnect:
		return "connect"
	case ExitPartial:
		return "partial"
	default:
		return "remote"
	}
}

func writeText(w io.Writer, text string) {
	if text == "" {
		return
	}
	if _, err := io.WriteString(w, text); err != nil {
		return
	}
	if !strings.HasSuffix(text, "\n") {
		io.WriteString(w, "\n")
	}
}
