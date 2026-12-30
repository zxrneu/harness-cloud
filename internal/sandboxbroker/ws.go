package sandboxbroker

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	wsGUID                 = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsOpcodeContinuation   = 0x0
	wsOpcodeText           = 0x1
	wsOpcodeBinary         = 0x2
	wsOpcodeClose          = 0x8
	wsOpcodePing           = 0x9
	wsOpcodePong           = 0xA
	maxWSFramePayloadBytes = 4 << 20 // 4 MiB max frame/message payload
)

// WSConn is a pure-stdlib RFC 6455 server WebSocket connection with mutex-serialized frame writes.
type WSConn struct {
	conn      net.Conn
	br        *bufio.Reader
	bw        *bufio.Writer
	writeMu   sync.Mutex
	closed    atomic.Bool
	closeOnce sync.Once
}

func headerContainsToken(h http.Header, key, token string) bool {
	for _, v := range h.Values(key) {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func isWebSocketUpgradeRequest(r *http.Request) bool {
	return headerContainsToken(r.Header, "Connection", "upgrade") &&
		strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket")
}

// UpgradeWebSocket performs an RFC 6455 server handshake over http.Hijacker without negotiating extensions.
func UpgradeWebSocket(w http.ResponseWriter, r *http.Request) (*WSConn, error) {
	if r.Method != http.MethodGet {
		return nil, errors.New("websocket: handshake requires GET")
	}
	if !isWebSocketUpgradeRequest(r) {
		return nil, errors.New("websocket: missing Upgrade: websocket headers")
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		return nil, errors.New("websocket: unsupported Sec-WebSocket-Version (expected 13)")
	}
	wsKey := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	decodedKey, err := base64.StdEncoding.DecodeString(wsKey)
	if err != nil || len(decodedKey) != 16 {
		return nil, errors.New("websocket: invalid Sec-WebSocket-Key")
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("websocket: ResponseWriter does not implement http.Hijacker")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}

	acceptSum := sha1.Sum([]byte(wsKey + wsGUID))
	acceptVal := base64.StdEncoding.EncodeToString(acceptSum[:])

	respLines := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + acceptVal + "\r\n\r\n"

	if _, err := rw.Writer.WriteString(respLines); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Writer.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})

	return &WSConn{
		conn: conn,
		br:   rw.Reader,
		bw:   rw.Writer,
	}, nil
}

// ReadMessage reads the next complete data message (Text or Binary), transparently replying to Ping frames,
// echoing Close frames, unmasking client payloads, and reassembling fragmented frames up to 4 MiB.
func (c *WSConn) ReadMessage() (opcode byte, data []byte, err error) {
	var (
		fragOpcode byte
		fragBuf    []byte
		inFrag     bool
	)

	for {
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return 0, nil, err
		}
		fin := (hdr[0] & 0x80) != 0
		rsv := hdr[0] & 0x70
		op := hdr[0] & 0x0F
		masked := (hdr[1] & 0x80) != 0
		lenCode := uint64(hdr[1] & 0x7F)

		if rsv != 0 || !masked {
			_ = c.WriteClose(1002, "protocol error")
			return 0, nil, errors.New("websocket: client frame violated RSV=0 or MASK=1")
		}

		payloadLen := lenCode
		switch lenCode {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			payloadLen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return 0, nil, err
			}
			payloadLen = binary.BigEndian.Uint64(ext[:])
		}

		if payloadLen > maxWSFramePayloadBytes {
			_ = c.WriteClose(1009, "message too large")
			return 0, nil, errors.New("websocket: frame exceeds max payload")
		}

		var maskKey [4]byte
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return 0, nil, err
		}
		payload := make([]byte, int(payloadLen))
		if payloadLen > 0 {
			if _, err := io.ReadFull(c.br, payload); err != nil {
				return 0, nil, err
			}
			for i := range payload {
				payload[i] ^= maskKey[i&3]
			}
		}

		// Control frames (Close, Ping, Pong) must not be fragmented and must have len <= 125.
		if op >= 0x8 {
			if !fin || payloadLen > 125 {
				_ = c.WriteClose(1002, "invalid control frame")
				return 0, nil, errors.New("websocket: invalid control frame")
			}
			switch op {
			case wsOpcodePing:
				_ = c.writeFrame(wsOpcodePong, payload)
				continue
			case wsOpcodePong:
				continue
			case wsOpcodeClose:
				_ = c.writeFrame(wsOpcodeClose, payload)
				_ = c.Close()
				return 0, nil, io.EOF
			default:
				_ = c.WriteClose(1002, "unknown control opcode")
				return 0, nil, fmt.Errorf("websocket: unknown control opcode %d", op)
			}
		}

		switch op {
		case wsOpcodeText, wsOpcodeBinary:
			if inFrag {
				_ = c.WriteClose(1002, "unexpected data frame during fragmentation")
				return 0, nil, errors.New("websocket: unexpected data opcode during fragmentation")
			}
			if fin {
				return op, payload, nil
			}
			inFrag = true
			fragOpcode = op
			fragBuf = append(fragBuf[:0], payload...)

		case wsOpcodeContinuation:
			if !inFrag {
				_ = c.WriteClose(1002, "unexpected continuation frame")
				return 0, nil, errors.New("websocket: unexpected continuation frame")
			}
			if len(fragBuf)+len(payload) > maxWSFramePayloadBytes {
				_ = c.WriteClose(1009, "fragmented message too large")
				return 0, nil, errors.New("websocket: fragmented message exceeds max payload")
			}
			fragBuf = append(fragBuf, payload...)
			if fin {
				out := make([]byte, len(fragBuf))
				copy(out, fragBuf)
				inFrag = false
				fragBuf = nil
				return fragOpcode, out, nil
			}

		default:
			_ = c.WriteClose(1002, "unsupported opcode")
			return 0, nil, fmt.Errorf("websocket: unsupported opcode %d", op)
		}
	}
}

func (c *WSConn) writeFrame(opcode byte, payload []byte) error {
	if c.closed.Load() && opcode != wsOpcodeClose {
		return net.ErrClosed
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var hdr [10]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	hdrLen := 2
	n := len(payload)
	switch {
	case n < 126:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}

	_ = c.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	if _, err := c.bw.Write(hdr[:hdrLen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := c.bw.Write(payload); err != nil {
			return err
		}
	}
	return c.bw.Flush()
}

// WriteText writes an unmasked UTF-8 text frame to the client.
func (c *WSConn) WriteText(msg string) error {
	return c.writeFrame(wsOpcodeText, []byte(msg))
}

// WriteBinary writes an unmasked binary frame to the client.
func (c *WSConn) WriteBinary(data []byte) error {
	return c.writeFrame(wsOpcodeBinary, data)
}

// WriteJSON marshals v to JSON and writes it as a UTF-8 text frame.
func (c *WSConn) WriteJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeFrame(wsOpcodeText, raw)
}

// WriteClose sends an RFC 6455 Close frame with status code and short reason, then closes the underlying socket.
func (c *WSConn) WriteClose(code uint16, reason string) error {
	if len(reason) > 100 {
		reason = reason[:100]
	}
	buf := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(buf[:2], code)
	copy(buf[2:], reason)
	_ = c.writeFrame(wsOpcodeClose, buf)
	return c.Close()
}

// Close closes the underlying hijacked TCP socket idempotently.
func (c *WSConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		err = c.conn.Close()
	})
	return err
}
