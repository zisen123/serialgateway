package http

import (
	"testing"
	"time"
)

func TestPutConfigRejectsADBStartupChanges(t *testing.T) {
	for _, field := range []string{"disabled", "executable", "startup_timeout"} {
		t.Run(field, func(t *testing.T) {
			gw, runtime, _ := reloadGateway(t)
			cfg := runtime.Config()
			before := cfg.ADBServer
			switch field {
			case "disabled":
				cfg.ADBServer.Disabled = true
			case "executable":
				cfg.ADBServer.Executable = "C:/tools/adb.exe"
			case "startup_timeout":
				cfg.ADBServer.StartupTimeout = time.Second
			}
			response := requestJSON(t, gw.Handler(), "PUT", "/api/config", cfg)
			if response.Code != 400 || runtime.Config().ADBServer != before {
				t.Fatalf("全局 ADB 配置热改被接受: %d %s", response.Code, response.Body.String())
			}
		})
	}
}
