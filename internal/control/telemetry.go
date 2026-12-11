package control

import (
	"strings"
	"time"

	"dellfanctl/internal/model"
	"dellfanctl/internal/reporting"
	"dellfanctl/internal/statsd"
	"dellfanctl/internal/telemetry"
)

func (c *Controller) publishTelemetry(summary map[string]float64, desired, commanded float64) {
	gauges := c.telemetryGauges(summary, desired, commanded)
	c.prometheus.Publish(gauges, time.Now())
	c.statsd.Publish(gauges)

	if c.store != nil || len(c.sinks) > 0 || c.statusPath != "" {
		snap := c.snapshot(summary, desired, commanded)
		c.store.Publish(snap)
		for _, sink := range c.sinks {
			sink.Publish(snap)
		}
		c.writeStatus(snap)
	}
}

func (c *Controller) telemetryGauges(summary map[string]float64, desired, commanded float64) []telemetry.Gauge {
	fault := 0.0
	if c.fallbackActive {
		fault = 1
	}
	gauges := []telemetry.Gauge{
		{Name: "heartbeat", Value: 1},
		{Name: "fault_active", Value: fault},
	}
	if desired >= 0 {
		gauges = append(gauges, telemetry.Gauge{Name: "pwm_desired", Value: desired})
	}
	if commanded >= 0 {
		gauges = append(gauges, telemetry.Gauge{Name: "pwm_commanded", Value: commanded})
	}

	type temperatures struct {
		sum   float64
		count int
	}
	byClass := make(map[model.SensorClass]temperatures)
	for _, sensor := range c.sensors {
		state := c.states[sensor.ID]
		if sensor.Disabled || state == nil || !state.emaInit {
			continue
		}
		switch sensor.Class {
		case model.ClassFanRPM:
			name := sensor.Name
			if name == "" {
				name = sensor.ID
			}
			name = strings.TrimSuffix(strings.TrimRight(statsd.Sanitize(name), "_"), "_rpm")
			name = strings.TrimRight(name, "_")
			gauges = append(gauges, telemetry.Gauge{Name: "fan_rpm", Labels: map[string]string{"fan": name}, Value: state.ema})
			if c.cfg.Compat.LegacyFanNames {
				gauges = append(gauges, telemetry.Gauge{Name: "fan_" + name + "_rpm", Value: state.ema})
			}
		case model.ClassCPU, model.ClassDisk, model.ClassInlet, model.ClassExhaust:
			temps := byClass[sensor.Class]
			temps.sum += state.ema
			temps.count++
			byClass[sensor.Class] = temps
		}
	}

	for _, metric := range []struct {
		group string
		class model.SensorClass
	}{
		{"cpu", model.ClassCPU},
		{"disks", model.ClassDisk},
		{"inlet", model.ClassInlet},
		{"exhaust", model.ClassExhaust},
	} {
		value, ok := summary[metric.group]
		if !ok {
			for _, group := range c.groups {
				if group.Name == metric.group {
					value, ok = c.aggregate(group)
					break
				}
			}
		}
		if !ok {
			if temps := byClass[metric.class]; temps.count > 0 {
				value, ok = temps.sum/float64(temps.count), true
			}
		}
		if ok {
			gauges = append(gauges, telemetry.Gauge{Name: "temp_" + metric.group, Value: value})
		}
	}

	return append(gauges, c.sensorGauges()...)
}

// sensorGauges exposes the discovered sensor model itself - one labelled
// series per sensor rather than one metric name per sensor - plus the
// inventory/approval state. Every gauge here is marked NoStatsD so the
// legacy StatsD wire (which has no labels) stays byte-for-byte unchanged.
func (c *Controller) sensorGauges() []telemetry.Gauge {
	gauges := make([]telemetry.Gauge, 0, len(c.sensors)+6)
	for _, sensor := range c.sensors {
		st := c.states[sensor.ID]
		if st == nil || !st.emaInit {
			continue
		}
		labels := map[string]string{
			"sensor": sensor.ID,
			"class":  string(sensor.Class),
			"name":   sensor.Name,
			"source": string(sensor.Source),
		}
		gauges = append(gauges, telemetry.Gauge{
			Name: "sensor_value", Labels: labels, Value: st.ema,
			Unit: sensor.Unit(), DeviceClass: reporting.HADeviceClass(sensor.Class),
			NoStatsD: true,
		})
		if st.staleTicks > 0 {
			gauges = append(gauges, telemetry.Gauge{Name: "sensor_stale", Labels: labels, Value: 1, NoStatsD: true})
		}
	}

	mode, _ := c.mode()
	pending, incomplete := 0.0, 0.0
	if c.gateStatus.Pending {
		pending = 1
	}
	if c.gateStatus.Incomplete {
		incomplete = 1
	}
	approved := 0.0
	if c.gateStatus.Approved {
		approved = 1
	}
	gauges = append(gauges,
		telemetry.Gauge{Name: "mode", Labels: map[string]string{"mode": string(mode)}, Value: 1, NoStatsD: true},
		telemetry.Gauge{Name: "pending_approval", Value: pending, NoStatsD: true},
		telemetry.Gauge{Name: "discovery_incomplete", Value: incomplete, NoStatsD: true},
		telemetry.Gauge{Name: "inventory_approved", Value: approved, NoStatsD: true},
		telemetry.Gauge{Name: "inventory_sensors", Value: float64(len(c.sensors)), NoStatsD: true},
		telemetry.Gauge{Name: "inventory_drift", Value: float64(c.gateStatus.Counts.Total()), NoStatsD: true},
	)
	return gauges
}
