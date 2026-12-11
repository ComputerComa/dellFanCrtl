package reporting

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"dellfanctl/internal/model"
	"dellfanctl/internal/state"
	"dellfanctl/internal/zabbix"
)

// lldRefresh re-sends low-level discovery data periodically even when the
// sensor set has not changed, so a rebuilt Zabbix template or a lost trapper
// item recovers without restarting the daemon.
const lldRefresh = 30 * time.Minute

// ZabbixSink publishes readings as trapper values plus low-level discovery
// data, so one item prototype per sensor creates items for new sensors
// instead of an operator maintaining an item per metric.
type ZabbixSink struct {
	cfg       model.Zabbix
	log       *slog.Logger
	client    *zabbix.Client
	interval  time.Duration
	keyPrefix string

	mu         sync.Mutex
	latest     *state.Snapshot
	lastLLD    time.Time
	lastLLDKey string
	lastSend   time.Time

	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewZabbixSink builds a Zabbix sink. It does not connect until the first
// publish, and a failure to reach the server never affects fan control.
func NewZabbixSink(cfg model.Zabbix, log *slog.Logger) *ZabbixSink {
	if log == nil {
		log = slog.Default()
	}
	interval := time.Duration(cfg.PublishInterval)
	if interval <= 0 {
		interval = 30 * time.Second
	}
	prefix := cfg.KeyPrefix
	if prefix == "" {
		prefix = "dellfanctl"
	}
	s := &ZabbixSink{
		cfg:       cfg,
		log:       log,
		client:    zabbix.New(cfg.Server, cfg.Port, time.Duration(cfg.Timeout)),
		interval:  interval,
		keyPrefix: prefix,
		done:      make(chan struct{}),
	}
	s.wg.Add(1)
	go s.loop()
	return s
}

// Name implements Sink.
func (s *ZabbixSink) Name() string { return "zabbix" }

// Publish records the newest snapshot; the worker sends it.
func (s *ZabbixSink) Publish(snap state.Snapshot) {
	s.mu.Lock()
	s.latest = &snap
	s.mu.Unlock()
}

// Close stops the worker.
func (s *ZabbixSink) Close() error {
	s.closeOnce.Do(func() {
		close(s.done)
		s.wg.Wait()
	})
	return nil
}

func (s *ZabbixSink) loop() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			s.mu.Lock()
			snap := s.latest
			s.mu.Unlock()
			if snap == nil {
				continue
			}
			s.send(*snap)
		}
	}
}

func (s *ZabbixSink) send(snap state.Snapshot) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	clock := snap.Time.Unix()
	if clock == 0 {
		clock = time.Now().Unix()
	}
	values := make([]zabbix.Value, 0, len(snap.Sensors)+len(snap.Groups)+6)
	add := func(key, value string) {
		values = append(values, zabbix.Value{Host: s.cfg.Host, Key: s.keyPrefix + "." + key, Value: value, Clock: clock})
	}

	for _, sensor := range snap.Sensors {
		id := SanitizeID(sensor.ID)
		if sensor.HasValue {
			add("sensor["+id+"]", strconv.FormatFloat(sensor.Value, 'f', 2, 64))
		}
		stale := "0"
		if sensor.Stale {
			stale = "1"
		}
		add("sensor.stale["+id+"]", stale)
	}
	for _, group := range snap.Groups {
		if !group.HasValue {
			continue
		}
		add("group["+SanitizeID(group.Name)+"]", strconv.FormatFloat(group.Value, 'f', 2, 64))
		add("group.fan_pct["+SanitizeID(group.Name)+"]", strconv.FormatFloat(group.FanPct, 'f', 1, 64))
	}
	if snap.HasPWM {
		add("pwm.desired", strconv.FormatFloat(snap.PWMDesired, 'f', 1, 64))
		add("pwm.commanded", strconv.FormatFloat(snap.PWMCommanded, 'f', 1, 64))
	}
	add("mode", string(snap.Mode))
	add("pending_approval", boolInt(snap.PendingApproval))
	add("discovery_incomplete", boolInt(snap.DiscoveryIncomplete))
	add("fault_active", boolInt(snap.Fallback))
	add("drift", strconv.Itoa(snap.Gate.Counts.Total()))
	add("last_tick", strconv.FormatInt(clock, 10))

	if err := s.client.SendValues(ctx, values); err != nil {
		s.log.Warn("zabbix send failed", "server", s.client.Addr(), "error", err)
		return
	}
	s.mu.Lock()
	s.lastSend = time.Now()
	s.mu.Unlock()

	if s.cfg.SendDiscovery {
		s.sendDiscovery(ctx, snap)
	}
}

func (s *ZabbixSink) sendDiscovery(ctx context.Context, snap state.Snapshot) {
	sensorRows := make([]map[string]string, 0, len(snap.Sensors))
	signature := make([]string, 0, len(snap.Sensors))
	for _, sensor := range snap.Sensors {
		sensorRows = append(sensorRows, map[string]string{
			"{#SENSOR.ID}":     SanitizeID(sensor.ID),
			"{#SENSOR.NAME}":   sensor.Name,
			"{#SENSOR.CLASS}":  string(sensor.Class),
			"{#SENSOR.SOURCE}": string(sensor.Source),
			"{#SENSOR.UNIT}":   UnitFor(sensor.Class),
			"{#SENSOR.ADDR}":   sensor.Address,
			"{#SENSOR.MODEL}":  sensor.Model,
			"{#SENSOR.SERIAL}": sensor.Serial,
		})
		signature = append(signature, sensor.ID+"|"+string(sensor.Class)+"|"+sensor.Model+"|"+sensor.Serial)
	}
	groupRows := make([]map[string]string, 0, len(snap.Groups))
	for _, group := range snap.Groups {
		groupRows = append(groupRows, map[string]string{
			"{#GROUP.NAME}":        SanitizeID(group.Name),
			"{#GROUP.LABEL}":       group.Name,
			"{#GROUP.AGGREGATION}": string(group.Aggregation),
		})
		signature = append(signature, "g:"+group.Name+"|"+string(group.Aggregation))
	}

	key := strings.Join(signature, "\n")
	s.mu.Lock()
	unchanged := key == s.lastLLDKey && time.Since(s.lastLLD) < lldRefresh
	if !unchanged {
		s.lastLLDKey = key
		s.lastLLD = time.Now()
	}
	s.mu.Unlock()
	if unchanged {
		return
	}

	if s.cfg.DiscoveryKey != "" {
		if err := s.client.SendDiscovery(ctx, s.cfg.Host, s.cfg.DiscoveryKey, sensorRows); err != nil {
			s.log.Warn("zabbix sensor discovery failed", "key", s.cfg.DiscoveryKey, "error", err)
		}
	}
	if s.cfg.GroupDiscoveryKey != "" {
		if err := s.client.SendDiscovery(ctx, s.cfg.Host, s.cfg.GroupDiscoveryKey, groupRows); err != nil {
			s.log.Warn("zabbix group discovery failed", "key", s.cfg.GroupDiscoveryKey, "error", err)
		}
	}
}

func boolInt(v bool) string {
	if v {
		return "1"
	}
	return "0"
}
