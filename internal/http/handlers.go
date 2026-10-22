package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zisen123/serialgateway/internal/config"
	"github.com/zisen123/serialgateway/internal/core"
	"github.com/zisen123/serialgateway/internal/serial"
	"github.com/zisen123/serialgateway/internal/ssh"
	"github.com/zisen123/serialgateway/internal/tunnel"
)

func writeJSON(w http.ResponseWriter, code int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(data)
}

func (gw *Gateway) handleGetPorts(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	ports, err := serial.ListPorts()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	cfg := gw.runtime.Config()
	result := make([]map[string]interface{}, 0, len(ports))
	for _, p := range ports {
		baudrate := cfg.SerialDefaults.Baudrate
		for _, cp := range cfg.Ports {
			if cp.Device == p.Device && cp.Baudrate != 0 {
				baudrate = cp.Baudrate
			}
		}
		sshPort := ssh.PortMapping(p.Device, cfg)
		status := "inactive"
		srv := gw.pm.GetServer(p.Device)
		if srv != nil && srv.IsRunning() {
			status = "active"
		}
		result = append(result, map[string]interface{}{
			"device":      p.Device,
			"description": p.Description,
			"hwid":        p.HWID,
			"baudrate":    baudrate,
			"ssh_port":    sshPort,
			"status":      status,
		})
	}
	writeJSON(w, 200, map[string]interface{}{"ports": result})
}

func (gw *Gateway) handleMappings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		gw.handleGetMappings(w, r)
	case "POST":
		gw.handleCreateMapping(w, r)
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

func (gw *Gateway) handleGetMappings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]interface{}{"mappings": gw.pm.Mappings()})
}

func (gw *Gateway) handleCreateMapping(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Device string `json:"device"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request body"})
		return
	}
	if req.Device == "" {
		writeJSON(w, 400, map[string]string{"error": "device is required"})
		return
	}
	srv, err := gw.runtime.AddMapping(req.Device)
	if err != nil {
		if strings.Contains(err.Error(), "already exists") {
			writeJSON(w, 409, map[string]string{"error": err.Error()})
		} else {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
		}
		return
	}
	writeJSON(w, 201, map[string]interface{}{
		"serial_port": req.Device,
		"ssh_port":    srv.Port(),
		"status":      "active",
	})
}

func (gw *Gateway) handleMappingDetail(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	parts := strings.Split(strings.TrimPrefix(path, "/api/mappings/"), "/")
	device := parts[0]

	if r.Method == "DELETE" && len(parts) == 1 {
		err := gw.runtime.RemoveMapping(device)
		if err != nil {
			code := http.StatusInternalServerError
			switch {
			case errors.Is(err, core.ErrMappingNotFound):
				code = http.StatusNotFound
			case errors.Is(err, tunnel.ErrStopped):
				code = http.StatusServiceUnavailable
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]interface{}{
			"device": device,
			"status": "removed",
		})
		return
	}

	srv := gw.pm.GetServer(device)
	if srv == nil {
		writeJSON(w, 404, map[string]string{"error": "mapping not found for " + device})
		return
	}
	if len(parts) >= 2 {
		switch parts[1] {
		case "tail":
			gw.handleTail(w, r, srv)
		case "log":
			gw.handleLog(w, r, srv)
		case "write":
			gw.handleWrite(w, r, srv)
		case "exec":
			gw.handleExec(w, r, srv)
		default:
			writeJSON(w, 404, map[string]string{"error": "unknown sub-path"})
		}
		return
	}
	writeJSON(w, 200, map[string]interface{}{
		"serial_port": srv.Device(),
		"ssh_port":    srv.Port(),
		"connected":   srv.Session().IsConnected(),
	})
}

func (gw *Gateway) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		writeJSON(w, 200, gw.runtime.Config())
	case "PUT":
		var newCfg *config.Config
		if err := decodeRequest(w, r, &newCfg); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid config: " + err.Error()})
			return
		}
		if newCfg == nil {
			writeJSON(w, 400, map[string]string{"error": "config must be an object, not null"})
			return
		}
		if _, err := gw.runtime.ApplyConfig(newCfg); err != nil {
			writeReloadError(w, err)
			return
		}
		writeJSON(w, 200, gw.runtime.Config())
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

func (gw *Gateway) handleTail(w http.ResponseWriter, r *http.Request, srv *ssh.SSHServer) {
	lines := 200
	if l := r.URL.Query().Get("lines"); l != "" {
		if n, err := strconv.Atoi(l); err == nil && n > 0 {
			lines = n
		}
	}
	entries := srv.Session().RingBuffer().Tail(lines)
	var textLines []string
	for _, e := range entries {
		textLines = append(textLines, e.Line)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(200)
	w.Write([]byte(strings.Join(textLines, "\n")))
}

func (gw *Gateway) handleLog(w http.ResponseWriter, r *http.Request, srv *ssh.SSHServer) {
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "text"
	}
	entries := srv.Session().RingBuffer().All()
	if format == "jsonl" {
		var lines []string
		for _, e := range entries {
			b, _ := json.Marshal(e)
			lines = append(lines, string(b))
		}
		content := strings.Join(lines, "\n")
		writeJSON(w, 200, map[string]interface{}{
			"device":  srv.Device(),
			"format":  "jsonl",
			"content": content,
			"bytes":   len(content),
		})
		return
	}
	var textLines []string
	for _, e := range entries {
		textLines = append(textLines, fmt.Sprintf("%s [%s] %s", e.TS.Format(time.RFC3339), srv.Device(), e.Line))
	}
	content := strings.Join(textLines, "\n")
	writeJSON(w, 200, map[string]interface{}{
		"device":  srv.Device(),
		"format":  "text",
		"content": content,
		"bytes":   len(content),
	})
}

func (gw *Gateway) handleWrite(w http.ResponseWriter, r *http.Request, srv *ssh.SSHServer) {
	cfg := gw.runtime.Config()
	if r.Method != "POST" {
		writeJSON(w, 405, map[string]string{"error": "method not allowed, use POST"})
		return
	}
	var req struct {
		Data string `json:"data"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid request body"})
		return
	}
	if req.Data == "" {
		writeJSON(w, 400, map[string]string{"error": "data is required"})
		return
	}

	sess := srv.Session()
	if !sess.IsConnected() {
		if err := sess.Open(); err != nil {
			writeJSON(w, 500, map[string]string{"error": fmt.Sprintf("serial open failed: %v", err)})
			return
		}
	}

	writeReq := serial.WriteRequest{
		Data: []byte(req.Data),
		Done: make(chan error, 1),
	}
	sess.WriteChannel() <- writeReq

	var writeErr error
	select {
	case writeErr = <-writeReq.Done:
	case <-time.After(cfg.SerialDefaults.WriteTimeout):
		writeErr = fmt.Errorf("write timeout")
	}

	if writeErr != nil {
		writeJSON(w, 500, map[string]string{"error": writeErr.Error()})
		return
	}

	time.Sleep(500 * time.Millisecond)

	entries := sess.RingBuffer().Tail(50)
	var responseLines []string
	for _, e := range entries {
		responseLines = append(responseLines, e.Line)
	}
	writeJSON(w, 200, map[string]interface{}{
		"sent":   req.Data,
		"output": strings.Join(responseLines, "\n"),
	})
}
