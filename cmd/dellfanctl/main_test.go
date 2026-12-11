package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeFakeIpmitool creates a stand-in for ipmitool that answers the two
// read-only commands discovery and the control loop use, and records every
// invocation (including raw fan commands) to <path>.calls.
func writeFakeIpmitool(t *testing.T, dir string) (string, string) {
	t.Helper()
	path := filepath.Join(dir, "ipmitool")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$0.calls"
case "$1 $2" in
  "sensor list")
    cat <<'EOF'
Temp | 42.000 | degrees C | ok
EOF
    ;;
  "sdr elist")
    cat <<'EOF'
Temp | 42.000 | degrees C | 3.1
EOF
    ;;
  *)
    exit 0
    ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path, path + ".calls"
}

func runAndCaptureLogs(t *testing.T, configPath string, extraArgs ...string) (string, error) {
	t.Helper()
	args := append([]string{"--config", configPath}, extraArgs...)
	logPath := filepath.Join(t.TempDir(), "stderr")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()

	var runErr error
	func() {
		previous := os.Stderr
		os.Stderr = logFile
		defer func() { os.Stderr = previous }()
		runErr = cmdRun(args)
	}()

	logs, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(logs), runErr
}

// TestRunRefusesManualControlWithoutApprovedInventory is the core safety
// property: a pre-v2 config, no approved inventory, and hardware that
// cannot be probed must leave the iDRAC in automatic mode and say so.
func TestRunRefusesManualControlWithoutApprovedInventory(t *testing.T) {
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

	logs, err := runAndCaptureLogs(t, config, "--dry-run", "--once")
	if err != nil {
		t.Fatalf("run with legacy config: %v", err)
	}

	const warning = "config key 'mqtt' is no longer used; safe to remove"
	if count := strings.Count(logs, warning); count != 1 || !strings.Contains(logs, "level=WARN msg=\""+warning+"\"") {
		t.Fatalf("expected one migration warning, got logs:\n%s", logs)
	}
	if strings.Contains(logs, "would enter manual fan control") {
		t.Fatalf("control entered manual mode without an approved inventory:\n%s", logs)
	}
	if !strings.Contains(logs, "NOT entering manual fan control") {
		t.Fatalf("expected an explicit pending-state report, got logs:\n%s", logs)
	}
	if !strings.Contains(logs, "would return fan control to iDRAC") {
		t.Fatalf("expected the daemon to assert iDRAC automatic mode, got logs:\n%s", logs)
	}
}

// TestRunEntersManualControlWhenInventoryMatches is the other half: with an
// approved inventory that live hardware matches, the daemon takes over the
// fans and drives them from the class-based group.
func TestRunEntersManualControlWhenInventoryMatches(t *testing.T) {
	dir := t.TempDir()
	ipmitool, calls := writeFakeIpmitool(t, dir)

	config := filepath.Join(dir, "config.yaml")
	policy := `version: 2
ipmitool_path: ` + ipmitool + `
smartctl_path: smartctl
poll_interval: 5s
dell:
  manual_mode_cmd: ["0x30", "0x30", "0x01", "0x00"]
  auto_mode_cmd: ["0x30", "0x30", "0x01", "0x01"]
  set_speed_prefix: ["0x30", "0x30", "0x02"]
  zones: ["0xff"]
smoothing:
  ema_alpha: 0.35
  max_step_up_pct: 6
  max_step_down_pct: 3
  min_change_pct: 1
  min_fan_pct: 12
  max_fan_pct: 100
  ramp_down_hold_ticks: 6
safety:
  global_crit_c: 75
  recover_hysteresis_c: 8
  recover_good_ticks: 12
  max_consecutive_errors: 5
  revert_on_exit: true
inventory:
  path: ` + filepath.Join(dir, "inventory.yaml") + `
  skip_smart: true
groups:
  - name: cpu
    classes: [cpu]
    aggregation: max
    enabled: true
    curve: [{temp_c: 30, fan_pct: 25}, {temp_c: 75, fan_pct: 100}]
logging:
  level: info
`
	if err := os.WriteFile(config, []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}

	inventoryYAML := `version: 1
approved_at: 2026-01-01T00:00:00Z
approved_by: test
source: probe
sensors:
  - id: ipmi-cpu1-temp
    name: CPU1 Temp
    class: cpu
    source: ipmi
    ipmi_name: Temp
    occurrence: 1
    entity: "3.1"
    required: true
`
	if err := os.WriteFile(filepath.Join(dir, "inventory.yaml"), []byte(inventoryYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	logs, err := runAndCaptureLogs(t, config, "--once")
	if err != nil {
		t.Fatalf("run: %v (logs:\n%s)", err, logs)
	}
	if !strings.Contains(logs, "entering manual fan control") {
		t.Fatalf("expected manual fan control, got logs:\n%s", logs)
	}
	if !strings.Contains(logs, "msg=tick") {
		t.Fatalf("expected a control tick, got logs:\n%s", logs)
	}

	recorded, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	got := string(recorded)
	if !strings.Contains(got, "raw 0x30 0x30 0x01 0x00") {
		t.Fatalf("manual-mode raw command was not sent:\n%s", got)
	}
	if !strings.Contains(got, "raw 0x30 0x30 0x02 0xff") {
		t.Fatalf("no fan speed command was sent:\n%s", got)
	}
	if !strings.Contains(got, "raw 0x30 0x30 0x01 0x01") {
		t.Fatalf("expected control to be handed back to the iDRAC on exit:\n%s", got)
	}
}
