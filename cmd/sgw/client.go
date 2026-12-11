package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ServerClient talks to one SerialGateway HTTP endpoint.
type ServerClient struct {
	Base string
	HTTP *http.Client
}

func newServerClient(srv ServerConfig, timeout time.Duration) *ServerClient {
	return &ServerClient{
		Base: strings.TrimRight(srv.URL, "/"),
		HTTP: &http.Client{Timeout: timeout},
	}
}

func (c *ServerClient) endpoint(path string, q url.Values) string {
	u := c.Base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func (c *ServerClient) get(ctx context.Context, path string, q url.Values) ([]byte, *CLIError) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint(path, q), nil)
	if err != nil {
		return nil, usageError("构造请求失败: "+err.Error(), "")
	}
	return c.read(req)
}

func (c *ServerClient) postJSON(ctx context.Context, path string, payload any) ([]byte, *CLIError) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, usageError("序列化请求失败: "+err.Error(), "")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(path, nil), bytes.NewReader(data))
	if err != nil {
		return nil, usageError("构造请求失败: "+err.Error(), "")
	}
	req.Header.Set("Content-Type", "application/json")
	return c.read(req)
}

func (c *ServerClient) read(req *http.Request) ([]byte, *CLIError) {
	resp, cerr := c.do(req)
	if cerr != nil {
		return nil, cerr
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, connectError("读取响应失败: "+err.Error(), "确认与 server 的连接稳定")
	}
	return body, nil
}

// stream starts a response and hands it back unread for SSE consumption. The
// caller owns resp.Body.
func (c *ServerClient) stream(ctx context.Context, path string, q url.Values) (*http.Response, *CLIError) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint(path, q), nil)
	if err != nil {
		return nil, usageError("构造请求失败: "+err.Error(), "")
	}
	return c.do(req)
}

func (c *ServerClient) do(req *http.Request) (*http.Response, *CLIError) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, transportError(err, c.Base)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, statusError(resp.StatusCode, body)
	}
	return resp, nil
}

func transportError(err error, base string) *CLIError {
	hint := "确认 server 已启动且地址可达: " + base
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return connectError("请求超时: "+err.Error(), hint)
	}
	if errors.Is(err, context.Canceled) {
		return connectError("请求已取消: "+err.Error(), hint)
	}
	return connectError("无法连接 server: "+err.Error(), hint)
}

func statusError(status int, body []byte) *CLIError {
	msg := extractErrorMessage(body)
	if msg == "" {
		msg = fmt.Sprintf("server 返回 HTTP %d", status)
	} else {
		msg = fmt.Sprintf("server 返回 HTTP %d: %s", status, msg)
	}
	hint := "检查命令参数与 server 日志"
	switch status {
	case http.StatusNotFound:
		hint = "运行 sgw mappings 查看可用的 device 与 ssh_port"
	case http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusConflict:
		hint = "检查命令参数；用 sgw help 查看用法"
	}
	return remoteError(msg, hint)
}

func extractErrorMessage(body []byte) string {
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err == nil && payload.Error != "" {
		return payload.Error
	}
	text := strings.TrimSpace(string(body))
	if len(text) > 300 {
		text = text[:300] + "..."
	}
	return text
}
