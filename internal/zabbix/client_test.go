package zabbix

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

type received struct {
	Request string            `json:"request"`
	Data    []json.RawMessage `json:"data"`
}

func fakeServer(t *testing.T, response string) (string, <-chan received) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	out := make(chan received, 4)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				header := make([]byte, len(protocolHeader)+8)
				if _, err := io.ReadFull(conn, header); err != nil {
					return
				}
				length := binary.LittleEndian.Uint64(header[len(protocolHeader):])
				body := make([]byte, length)
				if _, err := io.ReadFull(conn, body); err != nil {
					return
				}
				var req received
				if err := json.Unmarshal(body, &req); err != nil {
					return
				}
				out <- req

				buf := make([]byte, 0, len(protocolHeader)+8+len(response))
				buf = append(buf, protocolHeader...)
				buf = binary.LittleEndian.AppendUint64(buf, uint64(len(response)))
				buf = append(buf, response...)
				conn.Write(buf)
			}()
		}
	}()
	return listener.Addr().String(), out
}

func newClientFor(t *testing.T, addr string) *Client {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	portNum, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return New(host, portNum, 2*time.Second)
}

func TestSendValues(t *testing.T) {
	addr, requests := fakeServer(t, `{"response":"success","info":"processed: 2; failed: 0; total: 2"}`)
	client := newClientFor(t, addr)

	err := client.SendValues(context.Background(), []Value{
		{Host: "r730xd", Key: "dellfanctl.sensor[cpu1]", Value: "42.50", Clock: 1700000000},
		{Host: "r730xd", Key: "dellfanctl.mode", Value: "manual", Clock: 1700000000},
	})
	if err != nil {
		t.Fatalf("SendValues: %v", err)
	}

	req := <-requests
	if req.Request != "sender data" {
		t.Fatalf("request = %q, want \"sender data\"", req.Request)
	}
	if len(req.Data) != 2 {
		t.Fatalf("expected 2 values, got %d", len(req.Data))
	}
	var first Value
	if err := json.Unmarshal(req.Data[0], &first); err != nil {
		t.Fatal(err)
	}
	if first.Host != "r730xd" || first.Key != "dellfanctl.sensor[cpu1]" || first.Value != "42.50" || first.Clock != 1700000000 {
		t.Fatalf("unexpected first value: %+v", first)
	}
}

func TestSendDiscoveryEncodesRowsAsJSONString(t *testing.T) {
	addr, requests := fakeServer(t, `{"response":"success"}`)
	client := newClientFor(t, addr)

	rows := []map[string]string{
		{"{#SENSOR.ID}": "cpu1", "{#SENSOR.CLASS}": "cpu", "{#SENSOR.UNIT}": "°C"},
	}
	if err := client.SendDiscovery(context.Background(), "r730xd", "dellfanctl.sensors.discovery", rows); err != nil {
		t.Fatalf("SendDiscovery: %v", err)
	}

	req := <-requests
	var value Value
	if err := json.Unmarshal(req.Data[0], &value); err != nil {
		t.Fatal(err)
	}
	if value.Key != "dellfanctl.sensors.discovery" {
		t.Fatalf("discovery key = %q", value.Key)
	}
	var decoded []map[string]string
	if err := json.Unmarshal([]byte(value.Value), &decoded); err != nil {
		t.Fatalf("discovery value is not a JSON array string: %v (%q)", err, value.Value)
	}
	if len(decoded) != 1 || decoded[0]["{#SENSOR.ID}"] != "cpu1" {
		t.Fatalf("unexpected discovery rows: %+v", decoded)
	}
}

func TestSendValuesSurfacesServerRejection(t *testing.T) {
	addr, _ := fakeServer(t, `{"response":"failed","info":"host not found"}`)
	client := newClientFor(t, addr)

	err := client.SendValues(context.Background(), []Value{{Host: "nope", Key: "k", Value: "1"}})
	if err == nil {
		t.Fatal("expected an error when the server rejects the request")
	}
}

func TestSendValuesNoValuesIsNoop(t *testing.T) {
	client := New("127.0.0.1", 1, 100*time.Millisecond)
	if err := client.SendValues(context.Background(), nil); err != nil {
		t.Fatalf("sending nothing should not touch the network: %v", err)
	}
}

func TestDialFailureIsReported(t *testing.T) {
	client := New("127.0.0.1", 1, 200*time.Millisecond)
	err := client.SendValues(context.Background(), []Value{{Host: "h", Key: "k", Value: "1"}})
	if err == nil {
		t.Fatal("expected a dial error")
	}
}
