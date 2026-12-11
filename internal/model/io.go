package model

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

// Default returns a Config populated with sensible, hardware-agnostic
// defaults. Discovery fills in Sensors/Groups on top of this.
func Default() Config {
	return Config{
		Version:      1,
		IpmitoolPath: "ipmitool",
		SmartctlPath: "smartctl",
		PollInterval: Duration(5 * time.Second),
		Dell: DellRaw{
			ManualModeCmd:  []string{"0x30", "0x30", "0x01", "0x00"},
			AutoModeCmd:    []string{"0x30", "0x30", "0x01", "0x01"},
			SetSpeedPrefix: []string{"0x30", "0x30", "0x02"},
			Zones:          []string{"0xff"},
		},
		Smoothing: Smoothing{
			EMAAlpha:          0.35,
			MaxStepUpPct:      6,
			MaxStepDownPct:    3,
			MinChangePct:      1,
			MinFanPct:         12,
			MaxFanPct:         100,
			RampDownHoldTicks: 6, // 6 ticks * 5s default poll = 30s hold before ramping down further
		},
		Safety: Safety{
			GlobalCritC:          75,
			RecoverHysteresisC:   8,
			RecoverGoodTicks:     12, // ~1 minute at 5s poll
			MaxConsecutiveErrors: 5,
			RevertOnExit:         true,
		},
		Logging:    Logging{Level: "info"},
		StatsD:     StatsD{Addr: "127.0.0.1:8125", Prefix: "dellfanctl"},
		Prometheus: Prometheus{ListenAddr: "0.0.0.0:9836"},
		Compat:     Compat{LegacyFanNames: true},
		Inventory: InventorySettings{
			VerifyInterval: Duration(15 * time.Minute),
			ProbeTimeout:   Duration(90 * time.Second),
		},
		WebUI: WebUI{ListenAddr: "127.0.0.1:9837"},
		MQTT: MQTT{
			Port:            1883,
			TopicPrefix:     "dellfanctl",
			DiscoveryPrefix: "homeassistant",
			KeepAlive:       Duration(30 * time.Second),
		},
		Zabbix: Zabbix{
			Port:              10051,
			KeyPrefix:         "dellfanctl",
			DiscoveryKey:      "dellfanctl.sensors.discovery",
			GroupDiscoveryKey: "dellfanctl.groups.discovery",
			SendDiscovery:     true,
			Timeout:           Duration(5 * time.Second),
		},
	}
}

// Load reads and validates a config file from path.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	cfg := Default()
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	if err := doc.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	if len(doc.Content) > 0 && doc.Content[0].Kind == yaml.MappingNode {
		fields := doc.Content[0].Content
		for i := 0; i+1 < len(fields); i += 2 {
			switch fields[i].Value {
			case "sensors":
				cfg.LegacySensors = true
			case "mqtt":
				cfg.LegacyMQTT = hasUnknownKeys(fields[i+1], knownMQTTKeys)
			}
		}
	}
	if cfg.LegacyMQTT {
		// A pre-v2 mqtt block means something different from today's
		// reporting block (different topics, different discovery format).
		// Half-interpreting it would silently publish somewhere the
		// operator didn't ask for, so it is dropped entirely and the
		// daemon warns instead.
		cfg.MQTT = Default().MQTT
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return &cfg, nil
}

// SaveAtomic writes cfg to path as YAML, replacing any existing file. It
// writes to a temp file and renames it into place so a reader (including a
// restarting daemon) never observes a half-written policy, and it applies
// owner-only permissions.
func SaveAtomic(path string, cfg *Config) error {
	b, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("encoding config: %w", err)
	}
	out := append([]byte(configHeader), b...)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".config-*.yaml")
	if err != nil {
		return fmt.Errorf("creating temp config file: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return fmt.Errorf("writing config: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("setting config file permissions: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing config: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("replacing config %s: %w", path, err)
	}
	return nil
}

// Save writes cfg to path as YAML, preceded by an explanatory header
// comment. Refuses to silently clobber an existing file unless overwrite is
// true.
func Save(path string, cfg *Config, overwrite bool) error {
	if !overwrite {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("%s already exists (pass --force to overwrite)", path)
		}
	}
	b, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("encoding config: %w", err)
	}
	out := append([]byte(configHeader), b...)
	// Apply owner-only permissions to new and existing config files.
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return fmt.Errorf("writing config: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("setting config file permissions: %w", err)
	}
	return nil
}

const configHeader = `# dellfanctl control policy.
#
# This file is POLICY ONLY. Which sensors exist is recorded separately in
# the operator-approved hardware inventory (inventory.yaml by default), and
# groups select sensors from it by class or pattern, so a new drive joins
# "disks" without anyone editing this file.
#
# Review before enabling 'run':
#   - Check each group's "curve" points (temp_c -> fan_pct) for your
#     comfort/noise tradeoff. Groups with enabled: false are ignored by the
#     control loop.
#   - crit_c / safety.global_crit_c govern the fallback to iDRAC automatic
#     control; keep them well under your hardware's actual thermal limits.
#   - dell.zones controls how the "set fan speed" raw command is sent.
#     "0xff" (all zones) works on most 13G+ PowerEdge boards. If your fans
#     don't respond, try one byte per fan, e.g. ["0x00","0x01","0x02",...].
#   - sensor_overrides are sparse per-sensor exceptions; prefer classes.
#
# dellfanctl will NOT enter manual fan control until the live hardware
# matches the approved inventory. Approve changes with
# 'dellfanctl inventory approve' (or the web UI).
#
# Always test with 'dellfanctl run --dry-run' before running for real.

`

// knownMQTTKeys is the set of keys the current mqtt block understands. A
// block carrying anything else is a leftover from the pre-v2 MQTT
// integration, which had different semantics and was removed; Load flags
// it so the daemon can tell the operator to review it.
var knownMQTTKeys = map[string]bool{
	"enabled": true, "broker": true, "port": true, "client_id": true,
	"username": true, "password": true, "node_id": true, "topic_prefix": true,
	"ha_discovery": true, "discovery_prefix": true, "retain": true,
	"keepalive": true, "publish_interval": true,
}

func hasUnknownKeys(node *yaml.Node, known map[string]bool) bool {
	if node == nil || node.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if !known[node.Content[i].Value] {
			return true
		}
	}
	return false
}
