// Package statsd publishes best-effort gauges through a bounded UDP queue.
package statsd

import (
	"fmt"
	"net"
	"strings"
	"time"

	"dellfanctl/internal/model"
	"dellfanctl/internal/telemetry"
)

const queueSize = 16

type Publisher struct {
	conn   *net.UDPConn
	prefix string
	queue  chan []telemetry.Gauge
	done   chan struct{}
}

// New opens one UDP socket when enabled and starts its only writer.
func New(cfg model.StatsD) (*Publisher, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	if cfg.Prefix == "" || strings.Trim(cfg.Prefix, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_") != "" {
		return nil, fmt.Errorf("invalid StatsD prefix %q", cfg.Prefix)
	}
	addr, err := net.ResolveUDPAddr("udp", cfg.Addr)
	if err != nil {
		return nil, err
	}
	conn, err := net.DialUDP("udp", nil, addr)
	if err != nil {
		return nil, err
	}
	p := &Publisher{conn: conn, prefix: cfg.Prefix, queue: make(chan []telemetry.Gauge, queueSize), done: make(chan struct{})}
	go p.write()
	return p, nil
}

// Publish takes ownership of a tick's gauges. Only the control loop calls
// Publish and Close. On overflow, the oldest pending tick is discarded.
func (p *Publisher) Publish(gauges []telemetry.Gauge) {
	if p == nil {
		return
	}
	select {
	case p.queue <- gauges:
		return
	default:
	}
	select {
	case <-p.queue:
	default:
	}
	select {
	case p.queue <- gauges:
	default:
	}
}

func (p *Publisher) write() {
	defer close(p.done)
	defer p.conn.Close()
	for gauges := range p.queue {
		// Bound the entire batch, including during a one-tick run's shutdown.
		p.conn.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
		seen := make(map[string]bool, len(gauges))
		for _, gauge := range gauges {
			if gauge.NoStatsD {
				continue
			}
			name := gauge.StatsDName()
			if seen[name] {
				continue
			}
			seen[name] = true
			if _, err := p.conn.Write(formatGauge(p.prefix, gauge)); err != nil {
				break
			}
		}
	}
}

// Close finishes pending sends and releases the socket.
func (p *Publisher) Close() {
	if p == nil {
		return
	}
	close(p.queue)
	<-p.done
}

func formatGauge(prefix string, gauge telemetry.Gauge) []byte {
	return fmt.Appendf(nil, "%s.%s:%.2f|g", prefix, gauge.StatsDName(), gauge.Value)
}

// Sanitize makes a sensor name safe to use inside a metric leaf.
func Sanitize(name string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, strings.ToLower(name))
}
