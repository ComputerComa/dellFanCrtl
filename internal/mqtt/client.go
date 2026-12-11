// Package mqtt implements the small subset of MQTT 3.1.1 that a publisher
// needs: CONNECT (with optional will, username and password), PUBLISH at
// QoS 0/1, PINGREQ keepalive and DISCONNECT.
//
// It exists so MQTT reporting (including Home Assistant discovery) needs no
// third-party module: the binary stays dependency-free and keeps building
// in air-gapped environments.
package mqtt

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"
)

// Control packet types (high nibble of the fixed header).
const (
	typeConnect    = 1
	typeConnAck    = 2
	typePublish    = 3
	typePubAck     = 4
	typePingReq    = 12
	typePingResp   = 13
	typeDisconnect = 14
)

// Config describes how to reach a broker.
type Config struct {
	Broker   string
	Port     int
	ClientID string
	Username string
	Password string
	// KeepAlive is the CONNECT keep-alive; the client pings at half of it.
	KeepAlive time.Duration
	// CleanSession starts a fresh session on every connect.
	CleanSession bool
	// WillTopic/WillPayload register a last will (used for availability:
	// the broker publishes it if we vanish without a clean DISCONNECT).
	WillTopic   string
	WillPayload []byte
	WillRetain  bool
	// ConnectTimeout bounds dialing plus the CONNACK handshake.
	ConnectTimeout time.Duration
}

// Client is a connected publisher. It is safe for concurrent use.
type Client struct {
	conn   net.Conn
	reader *bufio.Reader

	mu       sync.Mutex
	keepAliv time.Duration
	nextID   uint16
	closed   bool

	dead     chan struct{}
	deadOnce sync.Once
}

// Dial connects to the broker and completes the CONNECT/CONNACK handshake.
func Dial(ctx context.Context, cfg Config) (*Client, error) {
	if cfg.Broker == "" {
		return nil, errors.New("mqtt: broker is required")
	}
	port := cfg.Port
	if port == 0 {
		port = 1883
	}
	if cfg.ClientID == "" {
		return nil, errors.New("mqtt: client id is required")
	}
	timeout := cfg.ConnectTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "tcp", net.JoinHostPort(cfg.Broker, strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("mqtt: dialing %s:%d: %w", cfg.Broker, port, err)
	}

	c := &Client{
		conn:     conn,
		reader:   bufio.NewReader(conn),
		keepAliv: cfg.KeepAlive,
		dead:     make(chan struct{}),
	}
	if c.keepAliv <= 0 {
		c.keepAliv = 30 * time.Second
	}

	deadline := time.Now().Add(timeout)
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return nil, err
	}
	if err := writePacket(conn, typeConnect<<4, connectBody(cfg, c.keepAliv)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("mqtt: sending CONNECT: %w", err)
	}
	header, body, err := readPacket(c.reader)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("mqtt: waiting for CONNACK: %w", err)
	}
	if header>>4 != typeConnAck {
		conn.Close()
		return nil, fmt.Errorf("mqtt: expected CONNACK, got packet type %d", header>>4)
	}
	if len(body) < 2 {
		conn.Close()
		return nil, errors.New("mqtt: malformed CONNACK")
	}
	if code := body[1]; code != 0 {
		conn.Close()
		return nil, fmt.Errorf("mqtt: broker refused connection (code %d)", code)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		return nil, err
	}

	go c.keepAliveLoop()
	return c, nil
}

// Dead is closed when the connection is lost, so callers can reconnect.
func (c *Client) Dead() <-chan struct{} { return c.dead }

func (c *Client) markDead() { c.deadOnce.Do(func() { close(c.dead) }) }

func (c *Client) keepAliveLoop() {
	interval := c.keepAliv / 2
	if interval <= 0 {
		interval = 15 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.dead:
			return
		case <-ticker.C:
			if err := c.Ping(); err != nil {
				c.markDead()
				return
			}
		}
	}
}

// Ping sends a PINGREQ. The broker's PINGRESP is left unread: this client
// only publishes, and QoS 1 acknowledgement reads drain whatever is queued.
func (c *Client) Ping() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("mqtt: connection closed")
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	if err := writePacket(c.conn, typePingReq<<4, nil); err != nil {
		c.markDead()
		return fmt.Errorf("mqtt: PINGREQ: %w", err)
	}
	return nil
}

// Publish sends payload to topic. qos must be 0 or 1; retain asks the
// broker to keep the message for future subscribers.
func (c *Client) Publish(ctx context.Context, topic string, payload []byte, qos byte, retain bool) error {
	if qos > 1 {
		return fmt.Errorf("mqtt: unsupported QoS %d (only 0 and 1 are implemented)", qos)
	}
	if topic == "" {
		return errors.New("mqtt: empty topic")
	}
	var body bytes.Buffer
	writeString(&body, topic)
	var packetID uint16
	if qos == 1 {
		packetID = c.allocateID()
		body.WriteByte(byte(packetID >> 8))
		body.WriteByte(byte(packetID))
	}
	body.Write(payload)

	header := byte(typePublish<<4) | (qos << 1)
	if retain {
		header |= 0x01
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("mqtt: connection closed")
	}
	deadline := time.Now().Add(15 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	if err := c.conn.SetWriteDeadline(deadline); err != nil {
		return err
	}
	if err := writePacket(c.conn, header, body.Bytes()); err != nil {
		c.markDead()
		return fmt.Errorf("mqtt: publishing %s: %w", topic, err)
	}
	if qos == 0 {
		return nil
	}
	if err := c.conn.SetReadDeadline(deadline); err != nil {
		return err
	}
	defer c.conn.SetReadDeadline(time.Time{})
	for {
		ackHeader, ackBody, err := readPacket(c.reader)
		if err != nil {
			c.markDead()
			return fmt.Errorf("mqtt: waiting for PUBACK of %s: %w", topic, err)
		}
		if ackHeader>>4 != typePubAck || len(ackBody) < 2 {
			continue // e.g. a PINGRESP; keep waiting for our acknowledgement
		}
		if got := uint16(ackBody[0])<<8 | uint16(ackBody[1]); got == packetID {
			return nil
		}
	}
}

func (c *Client) allocateID() uint16 {
	c.nextID++
	if c.nextID == 0 {
		c.nextID = 1
	}
	return c.nextID
}

// Close sends DISCONNECT and closes the socket.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_ = writePacket(c.conn, typeDisconnect<<4, nil)
	c.markDead()
	return c.conn.Close()
}

func connectBody(cfg Config, keepAlive time.Duration) []byte {
	var b bytes.Buffer
	writeString(&b, "MQTT")
	b.WriteByte(4) // protocol level: 3.1.1

	var flags byte
	if cfg.CleanSession {
		flags |= 0x02
	}
	if cfg.WillTopic != "" {
		flags |= 0x04
		if cfg.WillRetain {
			flags |= 0x20
		}
	}
	if cfg.Username != "" {
		flags |= 0x80
	}
	if cfg.Password != "" {
		flags |= 0x40
	}
	b.WriteByte(flags)

	seconds := int(keepAlive / time.Second)
	if seconds < 0 {
		seconds = 0
	}
	b.WriteByte(byte(seconds >> 8))
	b.WriteByte(byte(seconds))

	writeString(&b, cfg.ClientID)
	if cfg.WillTopic != "" {
		writeString(&b, cfg.WillTopic)
		writeBytes(&b, cfg.WillPayload)
	}
	if cfg.Username != "" {
		writeString(&b, cfg.Username)
	}
	if cfg.Password != "" {
		writeString(&b, cfg.Password)
	}
	return b.Bytes()
}

func writeString(b *bytes.Buffer, s string) {
	writeBytes(b, []byte(s))
}

func writeBytes(b *bytes.Buffer, v []byte) {
	b.WriteByte(byte(len(v) >> 8))
	b.WriteByte(byte(len(v)))
	b.Write(v)
}

func writePacket(w io.Writer, header byte, body []byte) error {
	buf := make([]byte, 0, len(body)+5)
	buf = append(buf, header)
	buf = appendRemainingLength(buf, len(body))
	buf = append(buf, body...)
	_, err := w.Write(buf)
	return err
}

func appendRemainingLength(buf []byte, n int) []byte {
	for {
		b := byte(n % 128)
		n /= 128
		if n > 0 {
			b |= 0x80
		}
		buf = append(buf, b)
		if n == 0 {
			return buf
		}
	}
}

func readPacket(r *bufio.Reader) (byte, []byte, error) {
	header, err := r.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	remaining, err := readRemainingLength(r)
	if err != nil {
		return 0, nil, err
	}
	body := make([]byte, remaining)
	if _, err := io.ReadFull(r, body); err != nil {
		return 0, nil, err
	}
	return header, body, nil
}

func readRemainingLength(r *bufio.Reader) (int, error) {
	multiplier := 1
	remaining := 0
	for i := 0; i < 4; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		remaining += int(b&127) * multiplier
		if b&128 == 0 {
			return remaining, nil
		}
		multiplier *= 128
		if i == 3 {
			return 0, errors.New("mqtt: malformed remaining length")
		}
	}
	return 0, errors.New("mqtt: malformed remaining length")
}
