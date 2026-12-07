package prometheus

import (
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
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
		if seen[gauge.Name] {
			continue
		}
		seen[gauge.Name] = true
		name := "dellfanctl_" + gauge.Name
		fmt.Fprintf(&body, "# TYPE %s gauge\n%s %.2f\n", name, name, gauge.Value)
	}
	fmt.Fprintf(&body, "# TYPE dellfanctl_last_tick_timestamp_seconds gauge\ndellfanctl_last_tick_timestamp_seconds %d\n", tickTime.Unix())
	snapshot := body.String()
	e.snapshot.Store(&snapshot)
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
