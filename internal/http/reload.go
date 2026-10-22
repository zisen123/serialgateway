package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/core"
	"github.com/zisen123/serialgateway/internal/tunnel"
	"gopkg.in/yaml.v3"
)

const maxConfigBody = 1 << 20

func decodeRequest(w http.ResponseWriter, r *http.Request, dst interface{}) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxConfigBody)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if err := decoder.Decode(new(interface{})); err != io.EOF {
		return fmt.Errorf("expected exactly one JSON object")
	}
	return nil
}

func writeReloadError(w http.ResponseWriter, err error) {
	var validation *core.ValidationError
	code := http.StatusInternalServerError
	if errors.As(err, &validation) {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func (gw *Gateway) handleReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"error": "method not allowed, use POST"})
		return
	}
	var add *core.Additions
	if err := decodeRequest(w, r, &add); err != nil {
		if err != io.EOF {
			writeJSON(w, 400, map[string]string{"error": "invalid reload request: " + err.Error()})
			return
		}
		if gw.configPath == "" {
			writeJSON(w, 400, map[string]string{"error": "no startup config path; provide a JSON additions object"})
			return
		}
		data, err := os.ReadFile(gw.configPath)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "cannot read startup config: " + err.Error()})
			return
		}
		// 只解析原始资源；默认值由 Runtime 按当前配置补齐，保留 CLI 端口覆盖。
		var cfg config.Config
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid startup config: " + err.Error()})
			return
		}
		resources := core.Resources(&cfg)
		add = &resources
	}
	if add == nil {
		writeJSON(w, 400, map[string]string{"error": "reload request must be an object, not null"})
		return
	}
	result, err := gw.runtime.Apply(*add)
	if err != nil {
		writeReloadError(w, err)
		return
	}
	// accepted 指后台隧道启动请求已登记，不表示远端 SSH 已连接。
	writeJSON(w, http.StatusAccepted, result)
}

func (gw *Gateway) handleTunnels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]string{"error": "method not allowed, use GET"})
		return
	}
	writeJSON(w, 200, map[string]interface{}{"tunnels": gw.runtime.Tunnels()})
}

func (gw *Gateway) handleTunnelDetail(w http.ResponseWriter, r *http.Request) {
	segment := strings.TrimPrefix(r.URL.EscapedPath(), "/api/tunnels/")
	name, err := url.PathUnescape(segment)
	if err != nil || name == "" || strings.Contains(segment, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a single tunnel name is required"})
		return
	}
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", http.MethodDelete)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed, use DELETE"})
		return
	}
	if err := gw.runtime.RemoveTunnel(name); err != nil {
		code := http.StatusInternalServerError
		switch {
		case errors.Is(err, tunnel.ErrNotFound):
			code = http.StatusNotFound
		case errors.Is(err, tunnel.ErrStopped):
			code = http.StatusServiceUnavailable
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"name": name, "status": "removed"})
}
