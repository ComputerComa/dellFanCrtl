package prometheus

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"dellfanctl/internal/model"
	"dellfanctl/internal/telemetry"
)

func TestDisabledExporter(t *testing.T) {
	exporter, err := Start(model.Prometheus{ListenAddr: "invalid address"}, nil)
	if err != nil || exporter != nil {
		t.Fatalf("disabled exporter = %v, %v", exporter, err)
	}
}

func TestScrapeLatestTick(t *testing.T) {
	exporter, err := Start(model.Prometheus{Enabled: true, ListenAddr: "127.0.0.1:0"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(exporter.Close)
	client := &http.Client{Timeout: time.Second}
	scrape := func() string {
		t.Helper()
		res, err := client.Get("http://" + exporter.server.Addr + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/plain; version=0.0.4; charset=utf-8" {
			t.Fatalf("scrape status %s, content type %q", res.Status, res.Header.Get("Content-Type"))
		}
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	if got := scrape(); got != "" {
		t.Fatalf("metrics before first tick: %q", got)
	}
	exporter.Publish([]telemetry.Gauge{{Name: "pwm_desired", Value: 23.7}}, time.Unix(100, 0))
	want := "# TYPE dellfanctl_pwm_desired gauge\ndellfanctl_pwm_desired 23.70\n" +
		"# TYPE dellfanctl_last_tick_timestamp_seconds gauge\ndellfanctl_last_tick_timestamp_seconds 100\n"
	if got := scrape(); got != want {
		t.Fatalf("scrape = %q, want %q", got, want)
	}
	exporter.Publish([]telemetry.Gauge{{Name: "fault_active", Value: 1}}, time.Unix(105, 0))
	if got := scrape(); strings.Contains(got, "pwm_desired") || !strings.Contains(got, "dellfanctl_fault_active 1.00\n") || !strings.Contains(got, "timestamp_seconds 105\n") {
		t.Fatalf("unexpected fallback scrape: %q", got)
	}
}

func TestPublishRendersLabelsWithStableOrderingAndEscaping(t *testing.T) {
	exporter := &Exporter{}
	exporter.Publish([]telemetry.Gauge{{
		Name: "fan_rpm",
		Labels: map[string]string{
			"z_key":   "line1\nline2",
			"a-key":   "quote\"",
			"1prefix": "slash\\",
		},
		Value: 2750,
	}}, time.Unix(123, 0))

	snapshot := exporter.snapshot.Load()
	if snapshot == nil {
		t.Fatal("missing snapshot")
	}
	want := "# TYPE dellfanctl_fan_rpm gauge\n" +
		"dellfanctl_fan_rpm{_prefix=\"slash\\\\\",a_key=\"quote\\\"\",z_key=\"line1\\nline2\"} 2750.00\n" +
		"# TYPE dellfanctl_last_tick_timestamp_seconds gauge\n" +
		"dellfanctl_last_tick_timestamp_seconds 123\n"
	if *snapshot != want {
		t.Fatalf("snapshot = %q, want %q", *snapshot, want)
	}
}

func TestPublishDualEmitInSameTick(t *testing.T) {
	exporter := &Exporter{}
	exporter.Publish([]telemetry.Gauge{
		{Name: "fan_rpm", Labels: map[string]string{"fan": "fan1"}, Value: 5280},
		{Name: "fan_fan1_rpm", Value: 5280},
	}, time.Unix(456, 0))

	snapshot := exporter.snapshot.Load()
	if snapshot == nil {
		t.Fatal("missing snapshot")
	}
	want := "# TYPE dellfanctl_fan_rpm gauge\n" +
		"dellfanctl_fan_rpm{fan=\"fan1\"} 5280.00\n" +
		"# TYPE dellfanctl_fan_fan1_rpm gauge\n" +
		"dellfanctl_fan_fan1_rpm 5280.00\n" +
		"# TYPE dellfanctl_last_tick_timestamp_seconds gauge\n" +
		"dellfanctl_last_tick_timestamp_seconds 456\n"
	if *snapshot != want {
		t.Fatalf("snapshot = %q, want %q", *snapshot, want)
	}
}
