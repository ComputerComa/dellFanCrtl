package reporting

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"dellfanctl/internal/model"
	"dellfanctl/internal/state"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// --- fake MQTT broker -------------------------------------------------------

type mqttMsg struct {
	topic   string
	payload string
	retain  bool
}

type mqttRecorder struct {
	mu   sync.Mutex
	msgs []mqttMsg
}

func (r *mqttRecorder) all() []mqttMsg {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]mqttMsg(nil), r.msgs...)
}

func (r *mqttRecorder) find(topic string) (mqttMsg, bool) {
	for _, m := range r.all() {
		if m.topic == topic {
			return m, true
		}
	}
	return mqttMsg{}, false
}

func startFakeBroker(t *testing.T) (host string, port int, rec *mqttRecorder) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	rec = &mqttRecorder{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveMQTT(conn, rec)
		}
	}()

	h, p, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	portNum, err := strconv.Atoi(p)
	if err != nil {
		t.Fatal(err)
	}
	return h, portNum, rec
}

func serveMQTT(conn net.Conn, rec *mqttRecorder) {
	defer conn.Close()
	for {
		header := make([]byte, 1)
		if _, err := io.ReadFull(conn, header); err != nil {
			return
		}
		remaining, err := readVarInt(conn)
		if err != nil {
			return
		}
		body := make([]byte, remaining)
		if _, err := io.ReadFull(conn, body); err != nil {
			return
		}
		switch header[0] >> 4 {
		case 1: // CONNECT
			conn.Write([]byte{0x20, 0x02, 0x00, 0x00})
		case 3: // PUBLISH
			topicLen := int(body[0])<<8 | int(body[1])
			topic := string(body[2 : 2+topicLen])
			rest := body[2+topicLen:]
			qos := (header[0] >> 1) & 0x03
			var packetID uint16
			if qos > 0 {
				packetID = uint16(rest[0])<<8 | uint16(rest[1])
				rest = rest[2:]
			}
			rec.mu.Lock()
			rec.msgs = append(rec.msgs, mqttMsg{topic: topic, payload: string(rest), retain: header[0]&0x01 == 1})
			rec.mu.Unlock()
			if qos == 1 {
				conn.Write([]byte{0x40, 0x02, byte(packetID >> 8), byte(packetID)})
			}
		case 12: // PINGREQ
			conn.Write([]byte{0xd0, 0x00})
		case 14: // DISCONNECT
			return
		}
	}
}

func readVarInt(r io.Reader) (int, error) {
	multiplier, value := 1, 0
	for i := 0; i < 4; i++ {
		b := make([]byte, 1)
		if _, err := io.ReadFull(r, b); err != nil {
			return 0, err
		}
		value += int(b[0]&127) * multiplier
		if b[0]&128 == 0 {
			return value, nil
		}
		multiplier *= 128
	}
	return 0, io.ErrUnexpectedEOF
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func sampleSnapshot() state.Snapshot {
	return state.Snapshot{
		Time:            time.Unix(1700000000, 0),
		Mode:            state.ModeAutoPending,
		Reason:          "hardware differs from the approved inventory",
		PendingApproval: true,
		Sensors: []state.SensorReading{
			{ID: "ipmi-cpu1-temp", Name: "CPU1 Temp", Class: model.ClassCPU, Source: model.SourceIPMI,
				Unit: "°C", Address: `ipmi "Temp" #1`, Value: 42, Raw: 42, HasValue: true, Required: true, CritC: 90},
			{ID: "smart-disk-1", Name: "Disk 1 Temp", Class: model.ClassDisk, Source: model.SourceSMART,
				Unit: "°C", Address: "/dev/bus/0 -d megaraid,1", Model: "ST4000", Serial: "AAA", Value: 31, HasValue: true, Stale: true, StaleTicks: 2},
		},
		Groups: []state.GroupReading{
			{Name: "disks", Classes: []model.SensorClass{model.ClassDisk}, Aggregation: model.AggAvg,
				Enabled: true, Value: 31, HasValue: true, FanPct: 26, Members: []string{"smart-disk-1"}},
		},
		Gate: state.GateStatus{Pending: true, Counts: state.DriftCounts{Added: 1}},
	}
}

func TestMQTTSinkPublishesStateAndHomeAssistantDiscovery(t *testing.T) {
	host, port, rec := startFakeBroker(t)
	cfg := model.MQTT{
		Enabled: true, Broker: host, Port: port, NodeID: "node", TopicPrefix: "dellfanctl",
		HADiscovery: true, DiscoveryPrefix: "homeassistant", Retain: true,
		KeepAlive: model.Duration(30 * time.Second), PublishInterval: model.Duration(50 * time.Millisecond),
	}
	sink := NewMQTTSink(cfg, "node", discardLogger())
	defer sink.Close()

	sink.Publish(sampleSnapshot())

	waitFor(t, "cpu state topic", func() bool {
		msg, ok := rec.find("dellfanctl/node/sensor/ipmi_cpu1_temp/state")
		return ok && msg.payload == "42.00"
	})
	waitFor(t, "mode topic", func() bool {
		msg, ok := rec.find("dellfanctl/node/mode/state")
		return ok && msg.payload == "auto_pending"
	})
	waitFor(t, "pending topic", func() bool {
		msg, ok := rec.find("dellfanctl/node/pending_approval/state")
		return ok && msg.payload == "ON"
	})
	waitFor(t, "availability", func() bool {
		msg, ok := rec.find("dellfanctl/node/availability")
		return ok && msg.payload == "online" && msg.retain
	})

	msg, ok := rec.find("homeassistant/sensor/dellfanctl_node_ipmi_cpu1_temp/config")
	if !ok {
		t.Fatal("missing Home Assistant discovery config for the CPU sensor")
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(msg.payload), &config); err != nil {
		t.Fatalf("discovery config is not JSON: %v", err)
	}
	if config["state_topic"] != "dellfanctl/node/sensor/ipmi_cpu1_temp/state" {
		t.Errorf("unexpected state_topic: %v", config["state_topic"])
	}
	if config["device_class"] != "temperature" || config["unit_of_measurement"] != "°C" {
		t.Errorf("expected temperature metadata, got %v / %v", config["device_class"], config["unit_of_measurement"])
	}
	if config["unique_id"] != "dellfanctl_node_ipmi_cpu1_temp" {
		t.Errorf("unexpected unique_id: %v", config["unique_id"])
	}
	if !msg.retain {
		t.Error("discovery configs must be retained")
	}

	if _, ok := rec.find("homeassistant/binary_sensor/dellfanctl_node_pending_approval/config"); !ok {
		t.Error("missing pending-approval binary sensor discovery")
	}
}

// --- fake Zabbix server -----------------------------------------------------

type zabbixRequest struct {
	Request string `json:"request"`
	Data    []struct {
		Host  string `json:"host"`
		Key   string `json:"key"`
		Value string `json:"value"`
		Clock int64  `json:"clock"`
	} `json:"data"`
}

func startFakeZabbix(t *testing.T) (host string, port int, requests <-chan zabbixRequest) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	out := make(chan zabbixRequest, 16)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				header := make([]byte, 13)
				if _, err := io.ReadFull(conn, header); err != nil {
					return
				}
				length := binary.LittleEndian.Uint64(header[5:])
				body := make([]byte, length)
				if _, err := io.ReadFull(conn, body); err != nil {
					return
				}
				var req zabbixRequest
				if err := json.Unmarshal(body, &req); err != nil {
					return
				}
				out <- req
				response := []byte(`{"response":"success","info":"processed"}`)
				buf := make([]byte, 0, 13+len(response))
				buf = append(buf, "ZBXD\x01"...)
				buf = binary.LittleEndian.AppendUint64(buf, uint64(len(response)))
				buf = append(buf, response...)
				conn.Write(buf)
			}()
		}
	}()

	h, p, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	portNum, err := strconv.Atoi(p)
	if err != nil {
		t.Fatal(err)
	}
	return h, portNum, out
}

func TestZabbixSinkPublishesValuesAndDiscovery(t *testing.T) {
	host, port, requests := startFakeZabbix(t)
	cfg := model.Zabbix{
		Enabled: true, Server: host, Port: port, Host: "r730xd",
		KeyPrefix: "dellfanctl", DiscoveryKey: "dellfanctl.sensors.discovery",
		GroupDiscoveryKey: "dellfanctl.groups.discovery", SendDiscovery: true,
		Timeout: model.Duration(2 * time.Second), PublishInterval: model.Duration(50 * time.Millisecond),
	}
	sink := NewZabbixSink(cfg, discardLogger())
	defer sink.Close()

	sink.Publish(sampleSnapshot())

	values := map[string]string{}
	var discoveryRows []map[string]string
	deadline := time.After(5 * time.Second)
	for len(values) < 8 || discoveryRows == nil {
		select {
		case req := <-requests:
			if req.Request != "sender data" {
				t.Fatalf("unexpected request type %q", req.Request)
			}
			for _, item := range req.Data {
				if item.Host != "r730xd" {
					t.Errorf("unexpected host %q", item.Host)
				}
				values[item.Key] = item.Value
				if item.Key == cfg.DiscoveryKey {
					if err := json.Unmarshal([]byte(item.Value), &discoveryRows); err != nil {
						t.Fatalf("sensor discovery value is not a JSON array: %v", err)
					}
				}
			}
		case <-deadline:
			t.Fatalf("timed out; got values=%v discovery=%v", values, discoveryRows)
		}
	}

	if got := values["dellfanctl.sensor[ipmi_cpu1_temp]"]; got != "42.00" {
		t.Errorf("sensor value = %q, want 42.00", got)
	}
	if got := values["dellfanctl.sensor.stale[smart_disk_1]"]; got != "1" {
		t.Errorf("stale flag = %q, want 1", got)
	}
	if got := values["dellfanctl.group[disks]"]; got != "31.00" {
		t.Errorf("group value = %q, want 31.00", got)
	}
	if got := values["dellfanctl.mode"]; got != "auto_pending" {
		t.Errorf("mode = %q", got)
	}
	if got := values["dellfanctl.pending_approval"]; got != "1" {
		t.Errorf("pending_approval = %q, want 1", got)
	}

	if len(discoveryRows) != 2 {
		t.Fatalf("expected 2 sensor discovery rows, got %d", len(discoveryRows))
	}
	row := discoveryRows[0]
	if row["{#SENSOR.ID}"] != "ipmi_cpu1_temp" || row["{#SENSOR.CLASS}"] != "cpu" || row["{#SENSOR.UNIT}"] != "°C" {
		t.Errorf("unexpected discovery row: %+v", row)
	}
	if discoveryRows[1]["{#SENSOR.SERIAL}"] != "AAA" {
		t.Errorf("hardware identity missing from discovery: %+v", discoveryRows[1])
	}
}

func TestSanitizers(t *testing.T) {
	if got := SanitizeID("Smart Disk-1/Temp"); got != "smart_disk_1_temp" {
		t.Errorf("SanitizeID = %q", got)
	}
	if got := SanitizeTopic("dellfanctl/"); got != "dellfanctl" {
		t.Errorf("SanitizeTopic = %q", got)
	}
	if got := HADeviceClass(model.ClassFanRPM); got != "" {
		t.Errorf("fan RPM should have no Home Assistant device class, got %q", got)
	}
	if got := UnitFor(model.ClassFanRPM); got != "RPM" {
		t.Errorf("UnitFor(fan) = %q", got)
	}
}
