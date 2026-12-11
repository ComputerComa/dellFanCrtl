package telemetry

import (
	"sort"
	"strings"
)

// Gauge is one numeric reading in a completed control tick.
type Gauge struct {
	Name   string
	Labels map[string]string
	Value  float64

	// Unit and DeviceClass are optional metadata used by structured sinks
	// (MQTT/Home Assistant discovery, Zabbix) to describe the series.
	Unit        string
	DeviceClass string

	// NoStatsD suppresses this gauge on the legacy StatsD wire. StatsD has
	// no labels, so per-sensor series would flatten into unbounded new
	// metric names; keeping them off that wire leaves existing Netdata
	// charts byte-for-byte unchanged.
	NoStatsD bool
}

// StatsDName returns the metric leaf used on the StatsD wire.
func (g Gauge) StatsDName() string {
	if len(g.Labels) == 0 {
		return g.Name
	}
	if g.Name == "fan_rpm" {
		if fan, ok := g.Labels["fan"]; ok {
			fan = sanitizeStatsDLeafPart(fan)
			if fan != "" {
				return "fan_" + fan + "_rpm"
			}
		}
	}
	keys := make([]string, 0, len(g.Labels))
	for key := range g.Labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var body strings.Builder
	body.WriteString(g.Name)
	for _, key := range keys {
		value := sanitizeStatsDLeafPart(g.Labels[key])
		if value == "" {
			continue
		}
		body.WriteByte('_')
		body.WriteString(sanitizeStatsDLeafPart(key))
		body.WriteByte('_')
		body.WriteString(value)
	}
	return strings.Trim(body.String(), "_")
}

func sanitizeStatsDLeafPart(part string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, strings.ToLower(part))
}
