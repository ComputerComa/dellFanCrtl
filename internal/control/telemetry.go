package control

import (
	"strings"
	"time"

	"dellfanctl/internal/model"
	"dellfanctl/internal/statsd"
	"dellfanctl/internal/telemetry"
)

func (c *Controller) publishTelemetry(summary map[string]float64, desired, commanded float64) {
	gauges := c.telemetryGauges(summary, desired, commanded)
	c.prometheus.Publish(gauges, time.Now())
	c.statsd.Publish(gauges)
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
	for _, sensor := range c.cfg.Sensors {
		state := c.states[sensor.ID]
		if sensor.Disabled || !state.emaInit {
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
			for _, group := range c.cfg.Groups {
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
	return gauges
}
