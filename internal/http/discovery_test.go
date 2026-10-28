package http

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zisen123/serialgateway/internal/core"
)

func TestPutConfigRejectsDiscoveryChanges(t *testing.T) {
	gw, runtime, _ := reloadGateway(t)
	original := runtime.Config()
	for _, discovery := range []map[string]interface{}{
		{"enabled": true, "scan_interval": int64(5000000000)},
		{"enabled": false, "scan_interval": int64(1000000000)},
		{"enabled": false, "scan_interval": int64(5000000000), "exclude": []string{"COM8"}},
	} {
		data, err := json.Marshal(original)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]interface{}
		if err := json.Unmarshal(data, &body); err != nil {
			t.Fatal(err)
		}
		body["serial_discovery"] = discovery
		w := requestJSON(t, gw.Handler(), "PUT", "/api/config", body)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "restart") {
			t.Fatalf("discovery change must require restart: %d %s", w.Code, w.Body.String())
		}
		if !reflect.DeepEqual(original, runtime.Config()) {
			t.Fatal("rejected discovery change altered runtime config")
		}
	}
	w := requestJSON(t, gw.Handler(), "PUT", "/api/config", original)
	if w.Code != 200 {
		t.Fatalf("unchanged discovery config rejected: %d %s", w.Code, w.Body.String())
	}
}

func TestReloadYAMLIgnoresDiscoverySettings(t *testing.T) {
	gw, runtime, pm := reloadGateway(t)
	device, _ := availableCOM(t, runtime.Config().SSH.BasePort)
	path := filepath.Join(t.TempDir(), "discovery.yaml")
	data := []byte(fmt.Sprintf("serial_discovery:\n  enabled: true\n  scan_interval: 1s\n  exclude: [COM8]\nports:\n  - device: %s\n    baudrate: 9600\n", device))
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	gw.configPath = path
	before, err := json.Marshal(runtime.Config())
	if err != nil {
		t.Fatal(err)
	}
	w := requestJSON(t, gw.Handler(), "POST", "/api/reload", nil)
	if w.Code != 202 || pm.GetServer(device) == nil {
		t.Fatalf("resource reload failed: %d %s", w.Code, w.Body.String())
	}
	after, err := json.Marshal(runtime.Config())
	if err != nil {
		t.Fatal(err)
	}
	var oldConfig, newConfig map[string]interface{}
	if err := json.Unmarshal(before, &oldConfig); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(after, &newConfig); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(oldConfig["serial_discovery"], newConfig["serial_discovery"]) {
		t.Fatal("resource reload changed discovery settings")
	}
	w = requestJSON(t, gw.Handler(), "POST", "/api/reload", core.Additions{})
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
}
