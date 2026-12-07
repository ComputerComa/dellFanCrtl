package statsd

import (
	"testing"

	"dellfanctl/internal/model"
	"dellfanctl/internal/telemetry"
)

func TestGaugeFormat(t *testing.T) {
	name := "fan_" + Sanitize("FAN 2/A.B") + "_rpm"
	if got, want := string(formatGauge("dellfanctl", telemetry.Gauge{Name: name, Value: 2750.125})), "dellfanctl.fan_fan_2_a_b_rpm:2750.12|g"; got != want {
		t.Fatalf("formatted gauge = %q, want %q", got, want)
	}
}

func TestGaugeFormatFromLabelledFanGauge(t *testing.T) {
	gauge := telemetry.Gauge{Name: "fan_rpm", Labels: map[string]string{"fan": "fan_2_a_b"}, Value: 2750.125}
	if got, want := string(formatGauge("dellfanctl", gauge)), "dellfanctl.fan_fan_2_a_b_rpm:2750.12|g"; got != want {
		t.Fatalf("formatted labelled gauge = %q, want %q", got, want)
	}
}

func TestDisabledDoesNotOpenSocket(t *testing.T) {
	for _, cfg := range []model.StatsD{{}, {Addr: "invalid UDP address", Prefix: "dellfanctl"}} {
		pub, err := New(cfg)
		if pub != nil || err != nil {
			t.Fatalf("disabled publisher = %v, %v", pub, err)
		}
		pub.Publish(nil)
		pub.Close()
	}
}

func TestQueueRetainsOnlyNewestTicks(t *testing.T) {
	// Leave the writer stopped so the queue stays full during overflow.
	p := &Publisher{queue: make(chan []telemetry.Gauge, queueSize)}
	const published = 10000
	for tick := 0; tick < published; tick++ {
		p.Publish([]telemetry.Gauge{{Name: "heartbeat", Value: float64(tick)}})
	}
	if got := len(p.queue); got != queueSize {
		t.Fatalf("queue length = %d, want %d", got, queueSize)
	}
	for want := published - queueSize; want < published; want++ {
		if got := (<-p.queue)[0].Value; got != float64(want) {
			t.Fatalf("queued tick = %v, want %d", got, want)
		}
	}
}
