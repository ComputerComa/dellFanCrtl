package prometheus

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"dellfanctl/internal/model"
	"dellfanctl/internal/telemetry"
)

// Exporter serves the most recent complete tick to each scraper.
type Exporter struct {
	server   *http.Server
	snapshot atomic.Pointer[string]
}

// Start binds the configured listener before starting the HTTP server.
func Start(cfg model.Prometheus, log *slog.Logger) (*Exporter, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return nil, err
	}
	exporter := &Exporter{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", exporter.serveMetrics)
	exporter.server = &http.Server{
		Addr:              listener.Addr().String(),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	go func() {
		if err := exporter.server.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Warn("Prometheus exporter stopped", "error", err)
		}
	}()
	log.Info("Prometheus exporter listening", "addr", listener.Addr().String())
	return exporter, nil
}

// Publish atomically replaces the metrics. A scrape never blocks the tick.
func (e *Exporter) Publish(gauges []telemetry.Gauge, tickTime time.Time) {
	if e == nil {
		return
	}
	var body strings.Builder
	seen := make(map[string]bool, len(gauges))
	for _, gauge := range gauges {
		name := "dellfanctl_" + gauge.Name
		if !seen[name] {
			seen[name] = true
			fmt.Fprintf(&body, "# TYPE %s gauge\n", name)
		}
		fmt.Fprintf(&body, "%s%s %.2f\n", name, formatLabels(gauge.Labels), gauge.Value)
	}
	fmt.Fprintf(&body, "# TYPE dellfanctl_last_tick_timestamp_seconds gauge\ndellfanctl_last_tick_timestamp_seconds %d\n", tickTime.Unix())
	snapshot := body.String()
	e.snapshot.Store(&snapshot)
}

func formatLabels(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	seen := make(map[string]bool, len(keys))
	var body strings.Builder
	for _, key := range keys {
		sanitized := sanitizeLabelKey(key)
		if seen[sanitized] {
			continue
		}
		seen[sanitized] = true
		if body.Len() == 0 {
			body.WriteByte('{')
		} else {
			body.WriteByte(',')
		}
		body.WriteString(sanitized)
		body.WriteString("=\"")
		body.WriteString(escapeLabelValue(labels[key]))
		body.WriteByte('"')
	}
	if body.Len() == 0 {
		return ""
	}
	body.WriteByte('}')
	return body.String()
}

func sanitizeLabelKey(key string) string {
	if key == "" {
		return "_"
	}
	var body strings.Builder
	for i, r := range key {
		if r > 127 {
			body.WriteByte('_')
			continue
		}
		if i == 0 {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '_' {
				body.WriteRune(r)
			} else {
				body.WriteByte('_')
			}
			continue
		}
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
			body.WriteRune(r)
		} else {
			body.WriteByte('_')
		}
	}
	out := body.String()
	if out == "" {
		return "_"
	}
	return out
}

func escapeLabelValue(value string) string {
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, "\"", "\\\"")
	return strings.ReplaceAll(value, "\n", "\\n")
}

func (e *Exporter) serveMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	if snapshot := e.snapshot.Load(); snapshot != nil {
		io.WriteString(w, *snapshot)
	}
}

func (e *Exporter) Close() {
	if e != nil {
		e.server.Close()
	}
}
