package control

import (
	"dellfanctl/internal/model"
	"dellfanctl/internal/statsd"
)

func (c *Controller) publishStatsD(summary map[string]float64, desired, commanded float64) {
	fault := 0.0
	if c.fallbackActive {
		fault = 1
	}
	gauges := []statsd.Gauge{
		{Name: "heartbeat", Value: 1},
		{Name: "fault_active", Value: fault},
	}
	if desired >= 0 {
		gauges = append(gauges, statsd.Gauge{Name: "pwm_desired", Value: desired})
	}
	if commanded >= 0 {
		gauges = append(gauges, statsd.Gauge{Name: "pwm_commanded", Value: commanded})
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
			gauges = append(gauges, statsd.Gauge{Name: "fan_" + statsd.Sanitize(name) + "_rpm", Value: state.ema})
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
			gauges = append(gauges, statsd.Gauge{Name: "temp_" + metric.group, Value: value})
		}
	}
	c.statsd.Publish(gauges)
}
