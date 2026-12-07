package control

import "testing"

func TestTelemetryGaugesFanLabelsAndLegacyCompat(t *testing.T) {
	c := New(testConfig(), nil, true)
	c.recordReading(c.states["cpu1"], 42)
	c.recordReading(c.states["fan1"], 2750)

	gauges := c.telemetryGauges(nil, -1, -1)
	var labelledFound, legacyFound bool
	for _, gauge := range gauges {
		switch gauge.Name {
		case "fan_rpm":
			if got := gauge.Labels["fan"]; got != "fan1" {
				t.Fatalf("fan_rpm label fan = %q, want fan1", got)
			}
			if gauge.Value != 2750 {
				t.Fatalf("fan_rpm value = %v, want 2750", gauge.Value)
			}
			labelledFound = true
		case "fan_fan1_rpm":
			if len(gauge.Labels) != 0 {
				t.Fatalf("legacy fan gauge labels = %v, want none", gauge.Labels)
			}
			if gauge.Value != 2750 {
				t.Fatalf("legacy fan value = %v, want 2750", gauge.Value)
			}
			legacyFound = true
		}
	}
	if !labelledFound || !legacyFound {
		t.Fatalf("gauges missing fan metrics: labelled=%v legacy=%v all=%v", labelledFound, legacyFound, gauges)
	}
}

func TestTelemetryGaugesFanLabelsWithoutLegacyCompat(t *testing.T) {
	cfg := testConfig()
	cfg.Compat.LegacyFanNames = false
	c := New(cfg, nil, true)
	c.recordReading(c.states["fan1"], 2750)

	gauges := c.telemetryGauges(nil, -1, -1)
	for _, gauge := range gauges {
		if gauge.Name == "fan_fan1_rpm" {
			t.Fatalf("unexpected legacy fan gauge when compat disabled: %v", gauge)
		}
	}
	for _, gauge := range gauges {
		if gauge.Name == "fan_rpm" {
			if got := gauge.Labels["fan"]; got != "fan1" {
				t.Fatalf("fan_rpm label fan = %q, want fan1", got)
			}
			return
		}
	}
	t.Fatalf("missing fan_rpm gauge: %v", gauges)
}
