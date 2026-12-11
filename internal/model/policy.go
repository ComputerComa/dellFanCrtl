package model

import (
	"fmt"
	"path/filepath"
	"regexp"
	"time"
)

// InventorySettings controls where the operator-approved hardware inventory
// lives (deliberately a separate file from this policy file - see
// internal/inventory) and how often a running daemon re-verifies live
// hardware against it.
type InventorySettings struct {
	// Path to the approved inventory file. Empty means "inventory.yaml
	// next to the policy file" (see Config.InventoryPath).
	Path string `yaml:"path"`
	// VerifyInterval is how often a running daemon re-probes hardware and
	// re-checks it against the approved inventory. A probe shells out to
	// ipmitool/smartctl, so this is deliberately much coarser than
	// poll_interval.
	VerifyInterval Duration `yaml:"verify_interval"`
	// ProbeTimeout bounds one full hardware probe.
	ProbeTimeout Duration `yaml:"probe_timeout,omitempty"`
	SkipIPMI     bool     `yaml:"skip_ipmi,omitempty"`
	SkipSMART    bool     `yaml:"skip_smart,omitempty"`
}

// WebUI configures the built-in HTTP interface (hardware/readings viewer,
// inventory approval, group/curve editing, reporting configuration).
type WebUI struct {
	Enabled bool `yaml:"enabled"`
	// ListenAddr defaults to loopback: the UI can approve inventory and
	// edit policy, so it must not be exposed by accident.
	ListenAddr string `yaml:"listen_addr"`
	// AuthToken, when set, is required as `Authorization: Bearer <token>`
	// (or a ?token= query parameter) on every request.
	AuthToken string `yaml:"auth_token,omitempty"`
}

// MQTT configures the optional MQTT publisher, including Home Assistant
// MQTT discovery.
type MQTT struct {
	Enabled bool   `yaml:"enabled"`
	Broker  string `yaml:"broker"`
	Port    int    `yaml:"port,omitempty"`
	// ClientID defaults to "dellfanctl-<hostname>".
	ClientID string `yaml:"client_id,omitempty"`
	Username string `yaml:"username,omitempty"`
	Password string `yaml:"password,omitempty"`
	// NodeID identifies this machine in topic paths and Home Assistant
	// unique IDs. Defaults to the hostname.
	NodeID string `yaml:"node_id,omitempty"`
	// TopicPrefix is the root of every state topic we publish.
	TopicPrefix string `yaml:"topic_prefix,omitempty"`
	// HADiscovery publishes retained Home Assistant MQTT discovery
	// configs, so sensors appear as entities without manual YAML.
	HADiscovery     bool     `yaml:"ha_discovery"`
	DiscoveryPrefix string   `yaml:"discovery_prefix,omitempty"`
	Retain          bool     `yaml:"retain"`
	KeepAlive       Duration `yaml:"keepalive,omitempty"`
	// PublishInterval throttles publishing (defaults to poll_interval).
	PublishInterval Duration `yaml:"publish_interval,omitempty"`
}

// Zabbix configures the native Zabbix sender integration. Readings are
// published as trapper items keyed by sensor id, and low-level discovery
// data is published to DiscoveryKey so item prototypes - not hand-made
// items per sensor - create the real items.
type Zabbix struct {
	Enabled bool   `yaml:"enabled"`
	Server  string `yaml:"server"`
	Port    int    `yaml:"port,omitempty"`
	// Host is the host name as configured in Zabbix (must match exactly).
	Host string `yaml:"host"`
	// KeyPrefix prefixes every item key we send.
	KeyPrefix string `yaml:"key_prefix,omitempty"`
	// DiscoveryKey receives per-sensor low-level discovery JSON.
	DiscoveryKey string `yaml:"discovery_key,omitempty"`
	// GroupDiscoveryKey receives per-group low-level discovery JSON.
	GroupDiscoveryKey string   `yaml:"group_discovery_key,omitempty"`
	SendDiscovery     bool     `yaml:"send_discovery"`
	PublishInterval   Duration `yaml:"publish_interval,omitempty"`
	Timeout           Duration `yaml:"timeout,omitempty"`
}

// SensorOverride is a sparse, per-sensor policy exception. It exists so
// policy stays expressed in terms of classes and groups (see Group) while
// still letting an operator pin one specific sensor when they really need
// to. Sensor matches an exact sensor id, an exact sensor identity key
// (see Sensor.Identity), or a regular expression matched against the
// sensor's name or id. Later matching entries win.
type SensorOverride struct {
	Sensor   string   `yaml:"sensor"`
	WarnC    *float64 `yaml:"warn_c,omitempty"`
	CritC    *float64 `yaml:"crit_c,omitempty"`
	MinRPM   *float64 `yaml:"min_rpm,omitempty"`
	Disabled *bool    `yaml:"disabled,omitempty"`
	// Required overrides the derived "drives an enabled group or is a fan"
	// rule. nil means "derive it".
	Required *bool `yaml:"required,omitempty"`
}

type compiledOverride struct {
	o  SensorOverride
	re *regexp.Regexp
}

func compileOverrides(overrides []SensorOverride) ([]compiledOverride, error) {
	out := make([]compiledOverride, 0, len(overrides))
	for _, o := range overrides {
		if o.Sensor == "" {
			return nil, fmt.Errorf("sensor_overrides entry with empty sensor")
		}
		re, err := regexp.Compile(o.Sensor)
		if err != nil {
			return nil, fmt.Errorf("sensor_overrides entry %q: invalid regular expression: %w", o.Sensor, err)
		}
		out = append(out, compiledOverride{o: o, re: re})
	}
	return out, nil
}

func (c compiledOverride) matches(s Sensor) bool {
	if c.o.Sensor == s.ID || c.o.Sensor == s.Identity() {
		return true
	}
	return c.re.MatchString(s.Name) || c.re.MatchString(s.ID)
}

// ApplyOverrides returns a copy of sensors with every matching
// sensor_overrides entry applied, in order (later entries win). The input
// slice is never modified.
func ApplyOverrides(sensors []Sensor, overrides []SensorOverride) ([]Sensor, error) {
	cos, err := compileOverrides(overrides)
	if err != nil {
		return nil, err
	}
	out := make([]Sensor, len(sensors))
	copy(out, sensors)
	for i := range out {
		for _, co := range cos {
			if !co.matches(out[i]) {
				continue
			}
			if co.o.WarnC != nil {
				out[i].WarnC = *co.o.WarnC
			}
			if co.o.CritC != nil {
				out[i].CritC = *co.o.CritC
			}
			if co.o.MinRPM != nil {
				out[i].MinRPM = *co.o.MinRPM
			}
			if co.o.Disabled != nil {
				out[i].Disabled = *co.o.Disabled
			}
		}
	}
	return out, nil
}

// groupMatches reports whether s belongs to g by class or by name/id
// pattern. Explicit SensorIDs membership is handled by ResolveGroups so it
// can also report references to sensors that no longer exist.
func groupMatches(g Group, re *regexp.Regexp, s Sensor) bool {
	for _, c := range g.Classes {
		if c == s.Class {
			return true
		}
	}
	if re != nil && (re.MatchString(s.Name) || re.MatchString(s.ID)) {
		return true
	}
	for _, id := range g.SensorIDs {
		if id == s.ID {
			return true
		}
	}
	return false
}

// ResolveGroups replaces each group's SensorIDs with the sensors it
// actually selects from the given inventory, so group membership follows
// discovery instead of a hand-maintained id list. Membership is the union
// of Classes, Match, and explicit SensorIDs, in inventory order, skipping
// disabled sensors. The second return value lists explicit sensor_ids
// references that don't resolve to any known sensor (e.g. a hand-added
// group left over from a hardware change) so callers can warn.
func ResolveGroups(groups []Group, sensors []Sensor) ([]Group, []string) {
	byID := make(map[string]Sensor, len(sensors))
	for _, s := range sensors {
		byID[s.ID] = s
	}
	out := make([]Group, 0, len(groups))
	var unresolved []string
	for _, g := range groups {
		var re *regexp.Regexp
		if g.Match != "" {
			re, _ = regexp.Compile(g.Match) // validated at load time
		}
		resolved := g
		ids := make([]string, 0, len(g.SensorIDs))
		seen := make(map[string]bool, len(g.SensorIDs))
		for _, s := range sensors {
			if s.Disabled || seen[s.ID] || !groupMatches(g, re, s) {
				continue
			}
			seen[s.ID] = true
			ids = append(ids, s.ID)
		}
		for _, id := range g.SensorIDs {
			if seen[id] {
				continue
			}
			s, ok := byID[id]
			if !ok || s.Disabled {
				unresolved = append(unresolved, fmt.Sprintf("%s->%s", g.Name, id))
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
		resolved.SensorIDs = ids
		out = append(out, resolved)
	}
	return out, unresolved
}

// MarkRequired recomputes every sensor's Required flag from the groups it
// actually drives: true for sensors in an enabled group and for all fan
// RPM sensors (a dead fan must always trip the fallback), false otherwise,
// unless a sensor_overrides entry pins it. It is a full, idempotent
// recompute rather than an "add" pass, so disabling a group stops its
// sensors from tripping the safety fallback.
func MarkRequired(sensors []Sensor, groups []Group, overrides []SensorOverride) {
	required := make(map[string]bool, len(sensors))
	for _, g := range groups {
		if !g.Enabled {
			continue
		}
		for _, id := range g.SensorIDs {
			required[id] = true
		}
	}
	cos, _ := compileOverrides(overrides) // already validated at load time
	for i := range sensors {
		base := required[sensors[i].ID] || sensors[i].Class == ClassFanRPM
		for _, co := range cos {
			if co.matches(sensors[i]) && co.o.Required != nil {
				base = *co.o.Required
			}
		}
		sensors[i].Required = base
	}
}

// ValidClass reports whether c is one of the known sensor classes.
func ValidClass(c SensorClass) bool {
	switch c {
	case ClassCPU, ClassInlet, ClassExhaust, ClassBoard, ClassDisk,
		ClassMemory, ClassPSU, ClassFanRPM, ClassUtilization, ClassPower, ClassOther:
		return true
	}
	return false
}

// InventoryPath returns the approved-inventory path for a policy file
// loaded from configPath, defaulting to inventory.yaml next to it.
func (c *Config) InventoryPath(configPath string) string {
	if c.Inventory.Path != "" {
		return c.Inventory.Path
	}
	return filepath.Join(filepath.Dir(configPath), "inventory.yaml")
}

// StatusFilePath returns where the daemon writes its headless status
// snapshot, defaulting to status.json next to the approved inventory.
func (c *Config) StatusFilePath(configPath string) string {
	if c.StatusPath != "" {
		return c.StatusPath
	}
	return filepath.Join(filepath.Dir(c.InventoryPath(configPath)), "status.json")
}

// ProbeTimeoutOr returns the configured probe timeout or fallback.
func (c *Config) ProbeTimeoutOr(fallback time.Duration) time.Duration {
	if c.Inventory.ProbeTimeout > 0 {
		return time.Duration(c.Inventory.ProbeTimeout)
	}
	return fallback
}
