// Package zabbix implements the Zabbix sender (trapper) protocol natively:
// a five-byte "ZBXD\x01" header, a little-endian payload length, and a JSON
// body. That is enough to publish readings and low-level discovery data to
// a Zabbix server without an agent or any third-party module.
//
// Readings are sent as trapper items keyed by sensor id, and discovery data
// is sent to a configured key so a single item prototype creates items for
// new sensors - no per-metric item has to be maintained by hand.
package zabbix

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

const protocolHeader = "ZBXD\x01"

// Value is one trapper item value.
type Value struct {
	Host  string `json:"host"`
	Key   string `json:"key"`
	Value string `json:"value"`
	Clock int64  `json:"clock"`
}

// Response is the server's reply to a sender request.
type Response struct {
	Response string `json:"response"`
	Info     string `json:"info"`
}

// Client talks to one Zabbix server/proxy.
type Client struct {
	addr    string
	timeout time.Duration
}

// New returns a client for server:port. timeout bounds one request
// including dialing.
func New(server string, port int, timeout time.Duration) *Client {
	if port == 0 {
		port = 10051
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &Client{addr: net.JoinHostPort(server, strconv.Itoa(port)), timeout: timeout}
}

// Addr returns the address this client sends to.
func (c *Client) Addr() string { return c.addr }

// SendValues publishes trapper values.
func (c *Client) SendValues(ctx context.Context, values []Value) error {
	if len(values) == 0 {
		return nil
	}
	payload := struct {
		Request string  `json:"request"`
		Data    []Value `json:"data"`
	}{Request: "sender data", Data: values}
	resp, err := c.send(ctx, payload)
	if err != nil {
		return err
	}
	if resp.Response != "success" {
		return fmt.Errorf("zabbix: server rejected values: %s", resp.Info)
	}
	return nil
}

// SendDiscovery publishes low-level discovery rows (macro -> value) to key.
// The rows are sent as a JSON array string, which is what a Zabbix trapper
// discovery item expects.
func (c *Client) SendDiscovery(ctx context.Context, host, key string, rows []map[string]string) error {
	encoded, err := json.Marshal(rows)
	if err != nil {
		return fmt.Errorf("zabbix: encoding discovery rows: %w", err)
	}
	return c.SendValues(ctx, []Value{{
		Host:  host,
		Key:   key,
		Value: string(encoded),
		Clock: time.Now().Unix(),
	}})
}

func (c *Client) send(ctx context.Context, payload any) (Response, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return Response{}, fmt.Errorf("zabbix: encoding request: %w", err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(reqCtx, "tcp", c.addr)
	if err != nil {
		return Response{}, fmt.Errorf("zabbix: dialing %s: %w", c.addr, err)
	}
	defer conn.Close()
	if deadline, ok := reqCtx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}

	buf := make([]byte, 0, len(protocolHeader)+8+len(body))
	buf = append(buf, protocolHeader...)
	buf = binary.LittleEndian.AppendUint64(buf, uint64(len(body)))
	buf = append(buf, body...)
	if _, err := conn.Write(buf); err != nil {
		return Response{}, fmt.Errorf("zabbix: sending request: %w", err)
	}

	header := make([]byte, len(protocolHeader)+8)
	if _, err := io.ReadFull(conn, header); err != nil {
		return Response{}, fmt.Errorf("zabbix: reading response header: %w", err)
	}
	if !bytes.HasPrefix(header, []byte(protocolHeader)) {
		return Response{}, fmt.Errorf("zabbix: unexpected response header %q", header[:len(protocolHeader)])
	}
	length := binary.LittleEndian.Uint64(header[len(protocolHeader):])
	if length > 1<<24 {
		return Response{}, fmt.Errorf("zabbix: implausible response length %d", length)
	}
	respBody := make([]byte, length)
	if _, err := io.ReadFull(conn, respBody); err != nil {
		return Response{}, fmt.Errorf("zabbix: reading response body: %w", err)
	}
	var resp Response
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return Response{}, fmt.Errorf("zabbix: parsing response: %w", err)
	}
	return resp, nil
}
