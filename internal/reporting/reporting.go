// Package reporting holds the integrations that publish control-loop state
// to external systems (MQTT with Home Assistant discovery, Zabbix). Every
// sink consumes the same state.Snapshot, so reporting always describes the
// discovered sensor model rather than a separately maintained list.
package reporting

import (
	"strings"

	"dellfanctl/internal/model"
	"dellfanctl/internal/state"
)

// Sink consumes control-loop snapshots. Implementations must not block the
// control loop: they buffer internally and publish asynchronously.
type Sink interface {
	// Name identifies the sink in logs.
	Name() string
	// Publish hands over one completed tick. It must return immediately.
	Publish(state.Snapshot)
	// Close flushes and releases resources.
	Close() error
}

// UnitFor returns the unit of measurement published for a sensor class.
func UnitFor(class model.SensorClass) string {
	switch class {
	case model.ClassFanRPM:
		return "RPM"
	case model.ClassCPU, model.ClassInlet, model.ClassExhaust, model.ClassBoard,
		model.ClassDisk, model.ClassMemory:
		return "°C"
	default:
		return ""
	}
}

// HADeviceClass maps a sensor class to a Home Assistant device class, or
// "" when Home Assistant has no sensible equivalent.
func HADeviceClass(class model.SensorClass) string {
	switch class {
	case model.ClassCPU, model.ClassInlet, model.ClassExhaust, model.ClassBoard,
		model.ClassDisk, model.ClassMemory:
		return "temperature"
	default:
		return ""
	}
}

// SanitizeID reduces s to [a-z0-9_], the intersection of what is safe in
// MQTT topics, Zabbix item keys and metric labels.
func SanitizeID(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}

// SanitizeTopic reduces s to characters that need no escaping in an MQTT
// topic path, preserving separators the operator may have configured.
func SanitizeTopic(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.', r == '/':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "/")
}
