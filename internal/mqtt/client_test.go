package mqtt

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"
)

type published struct {
	topic   string
	payload string
	qos     byte
	retain  bool
}

type fakeBroker struct {
	addr string

	mu        sync.Mutex
	connect   []byte
	published []published
	connAck   byte
	ackQoS1   bool
}

// newFakeBroker accepts a single connection, completes the CONNECT/CONNACK
// handshake and records every PUBLISH it receives.
func newFakeBroker(t *testing.T, connAckCode byte, ackQoS1 bool) *fakeBroker {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	b := &fakeBroker{addr: listener.Addr().String(), connAck: connAckCode, ackQoS1: ackQoS1}
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		reader := newReader(conn)

		header, body, err := readPacket(reader)
		if err != nil || header>>4 != typeConnect {
			return
		}
		b.mu.Lock()
		b.connect = body
		b.mu.Unlock()

		if err := writePacket(conn, typeConnAck<<4, []byte{0x00, b.connAck}); err != nil {
			return
		}
		if b.connAck != 0 {
			return
		}

		for {
			header, body, err := readPacket(reader)
			if err != nil {
				return
			}
			switch header >> 4 {
			case typePublish:
				topicLen := int(body[0])<<8 | int(body[1])
				topic := string(body[2 : 2+topicLen])
				rest := body[2+topicLen:]
				qos := (header >> 1) & 0x03
				var packetID uint16
				if qos > 0 {
					packetID = uint16(rest[0])<<8 | uint16(rest[1])
					rest = rest[2:]
				}
				b.mu.Lock()
				b.published = append(b.published, published{topic: topic, payload: string(rest), qos: qos, retain: header&0x01 == 1})
				b.mu.Unlock()
				if qos == 1 && b.ackQoS1 {
					_ = writePacket(conn, typePubAck<<4, []byte{byte(packetID >> 8), byte(packetID)})
				}
			case typePingReq:
				_ = writePacket(conn, typePingResp<<4, nil)
			case typeDisconnect:
				return
			}
		}
	}()
	return b
}

func newReader(conn net.Conn) *bufio.Reader {
	return bufio.NewReader(conn)
}

func (b *fakeBroker) records() ([]byte, []published) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.connect, append([]published(nil), b.published...)
}

func testConfig(broker string) Config {
	host, port, err := net.SplitHostPort(broker)
	if err != nil {
		panic(err)
	}
	portNum, err := strconv.Atoi(port)
	if err != nil {
		panic(err)
	}
	return Config{
		Broker:       host,
		Port:         portNum,
		ClientID:     "dellfanctl-test",
		Username:     "user",
		Password:     "secret",
		KeepAlive:    30 * time.Second,
		CleanSession: true,
		WillTopic:    "dellfanctl/node/availability",
		WillPayload:  []byte("offline"),
		WillRetain:   true,
	}
}

func TestDialPublishesAndSetsWill(t *testing.T) {
	broker := newFakeBroker(t, 0, true)
	client, err := Dial(context.Background(), testConfig(broker.addr))
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Publish(ctx, "dellfanctl/node/sensor/cpu1/state", []byte("42.50"), 0, true); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if err := client.Publish(ctx, "dellfanctl/node/mode/state", []byte("manual"), 1, false); err != nil {
		t.Fatalf("QoS 1 Publish: %v", err)
	}

	// Give the broker a moment to record the second packet.
	deadline := time.Now().Add(2 * time.Second)
	var connect []byte
	var got []published
	for time.Now().Before(deadline) {
		connect, got = broker.records()
		if len(got) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(got) != 2 {
		t.Fatalf("broker recorded %d publishes, want 2", len(got))
	}
	if got[0].topic != "dellfanctl/node/sensor/cpu1/state" || got[0].payload != "42.50" || !got[0].retain {
		t.Errorf("unexpected first publish: %+v", got[0])
	}
	if got[1].qos != 1 || got[1].payload != "manual" {
		t.Errorf("unexpected second publish: %+v", got[1])
	}

	// CONNECT body: 2-byte length + "MQTT", protocol level 4, flags, keepalive.
	if string(connect[2:6]) != "MQTT" || connect[6] != 4 {
		t.Fatalf("unexpected CONNECT header: %q", connect[:7])
	}
	flags := connect[7]
	if flags&0x04 == 0 {
		t.Error("will flag not set")
	}
	if flags&0x20 == 0 {
		t.Error("will retain flag not set")
	}
	if flags&0x80 == 0 || flags&0x40 == 0 {
		t.Error("username/password flags not set")
	}
	if flags&0x02 == 0 {
		t.Error("clean session flag not set")
	}
}

func TestDialFailsOnRefusedConnection(t *testing.T) {
	broker := newFakeBroker(t, 5, false) // 5 = not authorized
	if _, err := Dial(context.Background(), testConfig(broker.addr)); err == nil {
		t.Fatal("expected Dial to fail when the broker refuses the connection")
	}
}

func TestPublishRejectsUnsupportedQoS(t *testing.T) {
	broker := newFakeBroker(t, 0, false)
	client, err := Dial(context.Background(), testConfig(broker.addr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.Publish(context.Background(), "t", nil, 2, false); err == nil {
		t.Fatal("expected QoS 2 to be rejected")
	}
}

func TestRemainingLengthRoundTrip(t *testing.T) {
	for _, n := range []int{0, 1, 127, 128, 16383, 16384, 2097151} {
		buf := appendRemainingLength(nil, n)
		got, err := readRemainingLength(bufio.NewReader(bytes.NewReader(buf)))
		if err != nil {
			t.Fatalf("readRemainingLength(%d): %v", n, err)
		}
		if got != n {
			t.Fatalf("remaining length round trip: got %d, want %d", got, n)
		}
	}
}
