package control

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"dellfanctl/internal/model"
	"dellfanctl/internal/statsd"
)

func TestStatsDTick(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake ipmitool uses a POSIX shell")
	}
	listener := statsdListener(t)
	cfg := testConfig()
	cfg.StatsD.Addr = listener.LocalAddr().String()
	cfg.StatsD.Enabled = true
	cfg.Sensors[1].Name = "Fan1 RPM"
	cfg.Sensors = append(cfg.Sensors,
		model.Sensor{ID: "inlet", Class: model.ClassInlet, Source: model.SourceIPMI, IPMIName: "Inlet"},
		model.Sensor{ID: "exhaust", Class: model.ClassExhaust, Source: model.SourceIPMI, IPMIName: "Exhaust"},
		model.Sensor{ID: "disk", Class: model.ClassDisk, Source: model.SourceIPMI, IPMIName: "Disk Temp"},
	)
	cfg.Groups = append(cfg.Groups, model.Group{Name: "inlet", SensorIDs: []string{"inlet"}, Enabled: false})

	cfg.IpmitoolPath = filepath.Join(t.TempDir(), "ipmitool")
	calls := cfg.IpmitoolPath + ".calls"
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$0.calls"
cat <<'EOF'
Temp | 42.34 | degrees C | ok
Fan1 RPM | 2750 | RPM | ok
Inlet | 24.75 | degrees C | ok
Disk Temp | 35 | degrees C | ok
EOF
`
	if err := os.WriteFile(cfg.IpmitoolPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	c := New(cfg, slog.New(slog.NewJSONHandler(&logs, nil)), true)
	if err := c.Run(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(calls); err != nil || string(got) != "sensor list\n" {
		t.Fatalf("expected one sensor poll, got %q: %v", got, err)
	}

	want := map[string]string{
		"pwm_desired": "39.70", "pwm_commanded": "39.70", "temp_cpu": "42.34",
		"temp_inlet": "24.75", "temp_disks": "35.00", "fan_fan1_rpm": "2750.00", "heartbeat": "1.00", "fault_active": "0.00",
	}
	got := readStatsDGauges(t, listener)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("gauges = %v, want %v", got, want)
	}
	var tick struct {
		Message   string  `json:"msg"`
		Desired   float64 `json:"desired_pct"`
		Commanded float64 `json:"commanded_pct"`
	}
	decoder := json.NewDecoder(&logs)
	for tick.Message != "tick" {
		if err := decoder.Decode(&tick); err != nil {
			t.Fatalf("missing tick log: %v", err)
		}
	}
	for leaf, logged := range map[string]float64{"pwm_desired": tick.Desired, "pwm_commanded": tick.Commanded} {
		value, err := strconv.ParseFloat(got[leaf], 64)
		if err != nil || value != logged {
			t.Fatalf("%s = %v, log = %v, parse error = %v", leaf, value, logged, err)
		}
	}
}

func TestStatsDFallbackTick(t *testing.T) {
	listener := statsdListener(t)
	cfg := testConfig()
	cfg.StatsD.Addr, cfg.StatsD.Enabled = listener.LocalAddr().String(), true
	c := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), true)
	c.statsd = statsdPublisher(t, cfg.StatsD)
	c.recordReading(c.states["cpu1"], 95)
	c.recordReading(c.states["fan1"], 2750)
	c.applyTick(context.Background())
	c.statsd.Close()

	want := map[string]string{"heartbeat": "1.00", "fault_active": "1.00", "temp_cpu": "95.00", "fan_fan1_rpm": "2750.00"}
	if got := readStatsDGauges(t, listener); !reflect.DeepEqual(got, want) {
		t.Fatalf("fallback gauges = %v, want %v", got, want)
	}
}

func TestStatsDTicksWithUnreadListener(t *testing.T) {
	listener := statsdListener(t)
	cfg := testConfig()
	cfg.StatsD.Addr, cfg.StatsD.Enabled = listener.LocalAddr().String(), true
	c := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), true)
	c.statsd = statsdPublisher(t, cfg.StatsD)
	defer c.statsd.Close()
	c.recordReading(c.states["cpu1"], 45)
	c.recordReading(c.states["fan1"], 2750)

	const ticks = 10000
	start := time.Now()
	for i := 0; i < ticks; i++ {
		c.applyTick(context.Background())
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("%d ticks took %s with unread UDP listener", ticks, elapsed)
	}
}

func statsdListener(t *testing.T) net.PacketConn {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func statsdPublisher(t *testing.T, cfg model.StatsD) *statsd.Publisher {
	t.Helper()
	pub, err := statsd.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func readStatsDGauges(t *testing.T, listener net.PacketConn) map[string]string {
	t.Helper()
	got := make(map[string]string)
	var buf [1500]byte
	if err := listener.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	for {
		n, _, err := listener.ReadFrom(buf[:])
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				return got
			}
			t.Fatal(err)
		}
		name, value, found := strings.Cut(string(buf[:n]), ":")
		leaf, validPrefix := strings.CutPrefix(name, "dellfanctl.")
		value, validType := strings.CutSuffix(value, "|g")
		if !found || !validPrefix || !validType {
			t.Fatalf("invalid gauge: %q", buf[:n])
		}
		if _, seen := got[leaf]; seen {
			t.Fatalf("duplicate gauge: %q", leaf)
		}
		got[leaf] = value
	}
}
