package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunAcceptsLegacyMQTTConfig(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config.yaml")
	data := `ipmitool_path: nonexistent-dellfanctl-test-ipmitool
mqtt:
  enabled: true
  broker: ""
  qos: ignored
groups:
  - name: cpu
    aggregation: max
    enabled: true
    sensor_ids: [cpu]
    curve: [{temp_c: 30, fan_pct: 25}, {temp_c: 75, fan_pct: 100}]
sensors:
  - id: cpu
    class: cpu
    source: ipmi
    ipmi_name: Temp
`
	if err := os.WriteFile(config, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(dir, "stderr")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	func() {
		previous := os.Stderr
		os.Stderr = logFile
		defer func() { os.Stderr = previous }()
		if err := cmdRun([]string{"--config", config, "--dry-run", "--once"}); err != nil {
			t.Fatalf("run with legacy config: %v", err)
		}
	}()

	logs, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	const warning = "config key 'mqtt' is no longer used; safe to remove"
	if count := strings.Count(string(logs), warning); count != 1 || !strings.Contains(string(logs), "level=WARN msg=\""+warning+"\"") {
		t.Fatalf("expected one migration warning, got logs:\n%s", logs)
	}
	if !strings.Contains(string(logs), "would enter manual fan control") {
		t.Fatalf("control did not start, got logs:\n%s", logs)
	}
}
