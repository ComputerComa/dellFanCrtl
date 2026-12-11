package reporting

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"dellfanctl/internal/model"
	"dellfanctl/internal/mqtt"
	"dellfanctl/internal/state"
)

// discoveryRefresh is how often retained Home Assistant discovery configs
// are re-published even if the sensor set has not changed, so a broker that
// lost retained messages recovers on its own.
const discoveryRefresh = 30 * time.Minute

// MQTTSink publishes readings and Home Assistant discovery configs. It owns
// its connection, reconnects with backoff, and never blocks a control tick.
type MQTTSink struct {
	cfg  model.MQTT
	log  *slog.Logger
	node string

	prefix          string
	discoveryPrefix string
	interval        time.Duration

	mu            sync.Mutex
	client        *mqtt.Client
	latest        *state.Snapshot
	published     map[string]bool
	lastDiscovery time.Time
	lastPublish   time.Time
	backoff       time.Duration
	nextAttempt   time.Time

	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewMQTTSink builds an MQTT sink. node identifies this machine in topics
// and Home Assistant unique IDs.
func NewMQTTSink(cfg model.MQTT, node string, log *slog.Logger) *MQTTSink {
	if log == nil {
		log = slog.Default()
	}
	if node == "" {
		node = "dellfanctl"
	}
	prefix := SanitizeTopic(cfg.TopicPrefix)
	if prefix == "" {
		prefix = "dellfanctl"
	}
	discovery := SanitizeTopic(cfg.DiscoveryPrefix)
	if discovery == "" {
		discovery = "homeassistant"
	}
	interval := time.Duration(cfg.PublishInterval)
	if interval <= 0 {
		interval = 5 * time.Second
	}
	s := &MQTTSink{
		cfg:             cfg,
		log:             log,
		node:            SanitizeID(node),
		prefix:          prefix,
		discoveryPrefix: discovery,
		interval:        interval,
		published:       map[string]bool{},
		done:            make(chan struct{}),
	}
	s.wg.Add(1)
	go s.loop()
	return s
}

// Name implements Sink.
func (s *MQTTSink) Name() string { return "mqtt" }

// Publish records the newest snapshot; the worker sends it.
func (s *MQTTSink) Publish(snap state.Snapshot) {
	s.mu.Lock()
	s.latest = &snap
	s.mu.Unlock()
}

// Close stops the worker and disconnects cleanly (publishing "offline" to
// the availability topic so Home Assistant marks entities unavailable
// instead of showing stale values).
func (s *MQTTSink) Close() error {
	s.closeOnce.Do(func() {
		close(s.done)
		s.wg.Wait()
		s.mu.Lock()
		client := s.client
		s.client = nil
		s.mu.Unlock()
		if client != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = client.Publish(ctx, s.availabilityTopic(), []byte("offline"), 0, true)
			client.Close()
		}
	})
	return nil
}

func (s *MQTTSink) loop() {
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
			s.publish(*snap)
		}
	}
}

func (s *MQTTSink) publish(snap state.Snapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()

	client, err := s.ensureClient()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if s.cfg.HADiscovery {
		s.publishDiscovery(ctx, client, snap)
	}

	for _, sensor := range snap.Sensors {
		payload := "unknown"
		if sensor.HasValue {
			payload = strconv.FormatFloat(sensor.Value, 'f', 2, 64)
		}
		s.publishState(ctx, client, s.sensorTopic(sensor.ID), payload)
	}
	if snap.HasPWM {
		s.publishState(ctx, client, s.baseTopic()+"/pwm_desired/state", strconv.FormatFloat(snap.PWMDesired, 'f', 1, 64))
		s.publishState(ctx, client, s.baseTopic()+"/pwm_commanded/state", strconv.FormatFloat(snap.PWMCommanded, 'f', 1, 64))
	}
	s.publishState(ctx, client, s.baseTopic()+"/mode/state", string(snap.Mode))
	if snap.Reason != "" {
		s.publishState(ctx, client, s.baseTopic()+"/reason/state", snap.Reason)
	}
	s.publishState(ctx, client, s.baseTopic()+"/pending_approval/state", boolState(snap.PendingApproval))
	s.publishState(ctx, client, s.baseTopic()+"/fault_active/state", boolState(snap.Fallback))
	s.publishState(ctx, client, s.baseTopic()+"/discovery_incomplete/state", boolState(snap.DiscoveryIncomplete))
	s.lastPublish = time.Now()
}

func (s *MQTTSink) publishState(ctx context.Context, client *mqtt.Client, topic, payload string) {
	if err := client.Publish(ctx, topic, []byte(payload), 0, s.cfg.Retain); err != nil {
		s.log.Warn("mqtt publish failed", "topic", topic, "error", err)
		s.dropClient()
	}
}

// ensureClient connects (or reconnects) with bounded backoff. Callers must
// hold s.mu.
func (s *MQTTSink) ensureClient() (*mqtt.Client, error) {
	if s.client != nil {
		select {
		case <-s.client.Dead():
			s.dropClient()
		default:
			return s.client, nil
		}
	}
	if time.Now().Before(s.nextAttempt) {
		return nil, fmt.Errorf("mqtt: waiting before reconnect")
	}
	cfg := mqtt.Config{
		Broker:         s.cfg.Broker,
		Port:           s.cfg.Port,
		ClientID:       s.clientID(),
		Username:       s.cfg.Username,
		Password:       s.cfg.Password,
		KeepAlive:      time.Duration(s.cfg.KeepAlive),
		CleanSession:   true,
		WillTopic:      s.availabilityTopic(),
		WillPayload:    []byte("offline"),
		WillRetain:     true,
		ConnectTimeout: 10 * time.Second,
	}
	client, err := mqtt.Dial(context.Background(), cfg)
	if err != nil {
		s.backoff = nextBackoff(s.backoff)
		s.nextAttempt = time.Now().Add(s.backoff)
		s.log.Warn("mqtt connect failed", "broker", s.cfg.Broker, "error", err, "retry_in", s.backoff)
		return nil, err
	}
	s.client = client
	s.backoff = 0
	s.published = map[string]bool{}
	s.log.Info("mqtt connected", "broker", s.cfg.Broker, "node", s.node)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Publish(ctx, s.availabilityTopic(), []byte("online"), 0, true); err != nil {
		s.log.Warn("mqtt availability publish failed", "error", err)
	}
	return client, nil
}

func (s *MQTTSink) dropClient() {
	if s.client != nil {
		s.client.Close()
		s.client = nil
	}
	s.backoff = nextBackoff(s.backoff)
	s.nextAttempt = time.Now().Add(s.backoff)
}

func nextBackoff(current time.Duration) time.Duration {
	if current <= 0 {
		return 5 * time.Second
	}
	next := current * 2
	if next > 5*time.Minute {
		next = 5 * time.Minute
	}
	return next
}

func (s *MQTTSink) clientID() string {
	if s.cfg.ClientID != "" {
		return s.cfg.ClientID
	}
	return "dellfanctl-" + s.node
}

func (s *MQTTSink) baseTopic() string { return s.prefix + "/" + s.node }

func (s *MQTTSink) availabilityTopic() string { return s.baseTopic() + "/availability" }

func (s *MQTTSink) sensorTopic(id string) string {
	return s.baseTopic() + "/sensor/" + SanitizeID(id) + "/state"
}

// publishDiscovery emits retained Home Assistant MQTT discovery configs,
// one per entity, so sensors appear automatically. Callers must hold s.mu.
func (s *MQTTSink) publishDiscovery(ctx context.Context, client *mqtt.Client, snap state.Snapshot) {
	refresh := time.Since(s.lastDiscovery) >= discoveryRefresh
	device := map[string]any{
		"identifiers":  []string{"dellfanctl_" + s.node},
		"name":         "dellfanctl " + s.node,
		"manufacturer": "Dell",
		"model":        "PowerEdge",
	}

	emit := func(component, objectID, uniqueID string, config map[string]any) {
		key := component + "/" + uniqueID
		if !refresh && s.published[key] {
			return
		}
		config["unique_id"] = uniqueID
		config["object_id"] = objectID
		config["availability_topic"] = s.availabilityTopic()
		config["device"] = device
		payload, err := json.Marshal(config)
		if err != nil {
			return
		}
		topic := fmt.Sprintf("%s/%s/%s/config", s.discoveryPrefix, component, objectID)
		if err := client.Publish(ctx, topic, payload, 0, true); err != nil {
			s.log.Warn("mqtt discovery publish failed", "topic", topic, "error", err)
			s.dropClient()
			return
		}
		s.published[key] = true
	}

	for _, sensor := range snap.Sensors {
		id := SanitizeID(sensor.ID)
		config := map[string]any{
			"name":        sensor.Name,
			"state_topic": s.sensorTopic(sensor.ID),
		}
		if unit := UnitFor(sensor.Class); unit != "" {
			config["unit_of_measurement"] = unit
			config["state_class"] = "measurement"
		}
		if dc := HADeviceClass(sensor.Class); dc != "" {
			config["device_class"] = dc
		}
		emit("sensor", "dellfanctl_"+s.node+"_"+id, "dellfanctl_"+s.node+"_"+id, config)
	}

	numeric := func(name, topic string) map[string]any {
		return map[string]any{
			"name":                "dellfanctl " + name,
			"state_topic":         s.baseTopic() + "/" + topic + "/state",
			"unit_of_measurement": "%",
			"state_class":         "measurement",
		}
	}
	emit("sensor", "dellfanctl_"+s.node+"_pwm_desired", "dellfanctl_"+s.node+"_pwm_desired", numeric("PWM desired", "pwm_desired"))
	emit("sensor", "dellfanctl_"+s.node+"_pwm_commanded", "dellfanctl_"+s.node+"_pwm_commanded", numeric("PWM commanded", "pwm_commanded"))
	emit("sensor", "dellfanctl_"+s.node+"_mode", "dellfanctl_"+s.node+"_mode", map[string]any{
		"name":        "dellfanctl mode",
		"state_topic": s.baseTopic() + "/mode/state",
		"icon":        "mdi:fan",
	})

	binary := func(name, topic, deviceClass string) map[string]any {
		return map[string]any{
			"name":         "dellfanctl " + name,
			"state_topic":  s.baseTopic() + "/" + topic + "/state",
			"payload_on":   "ON",
			"payload_off":  "OFF",
			"device_class": deviceClass,
		}
	}
	emit("binary_sensor", "dellfanctl_"+s.node+"_pending_approval", "dellfanctl_"+s.node+"_pending_approval",
		binary("inventory approval pending", "pending_approval", "problem"))
	emit("binary_sensor", "dellfanctl_"+s.node+"_fault_active", "dellfanctl_"+s.node+"_fault_active",
		binary("safety fallback", "fault_active", "problem"))
	emit("binary_sensor", "dellfanctl_"+s.node+"_discovery_incomplete", "dellfanctl_"+s.node+"_discovery_incomplete",
		binary("discovery incomplete", "discovery_incomplete", "problem"))

	s.lastDiscovery = time.Now()
}

func boolState(v bool) string {
	if v {
		return "ON"
	}
	return "OFF"
}
