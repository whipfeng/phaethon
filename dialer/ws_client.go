package dialer

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"phaethon/util"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// dialWSClient performs a WebSocket client handshake over an established
// stream (TCP or TLS) and returns a net.Conn carrying binary frames.
// host is the HTTP Host header; path may include a query string.
func dialWSClient(ctx context.Context, conn net.Conn, host, path string) (net.Conn, error) {
	if path == "" {
		path = "/"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if host == "" {
		host = conn.RemoteAddr().String()
	}

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		return nil, fmt.Errorf("ws: rand key: %w", err)
	}
	key := base64.StdEncoding.EncodeToString(keyBytes[:])

	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"\r\n"

	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	} else {
		conn.SetDeadline(time.Now().Add(15 * time.Second))
	}
	if _, err := io.WriteString(conn, req); err != nil {
		return nil, fmt.Errorf("ws: write handshake: %w", err)
	}

	br := bufio.NewReaderSize(conn, 4096)
	resp, err := http.ReadResponse(br, &http.Request{Method: "GET"})
	if err != nil {
		return nil, fmt.Errorf("ws: read handshake: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		resp.Body.Close()
		return nil, fmt.Errorf("ws: unexpected status %s", resp.Status)
	}
	want := sha1.Sum([]byte(key + wsGUID))
	if got := resp.Header.Get("Sec-WebSocket-Accept"); got != "" &&
		got != base64.StdEncoding.EncodeToString(want[:]) {
		resp.Body.Close()
		return nil, fmt.Errorf("ws: bad Sec-WebSocket-Accept")
	}
	// Any bytes already buffered belong to the frame stream.
	var pending []byte
	if n := br.Buffered(); n > 0 {
		pending = make([]byte, n)
		if _, err := io.ReadFull(br, pending); err != nil {
			return nil, fmt.Errorf("ws: drain handshake buffer: %w", err)
		}
	}
	conn.SetDeadline(time.Time{})
	util.SetTCPNoDelay(conn)

	return &wsConn{Conn: conn, pending: pending}, nil
}

// wsConn adapts a WebSocket binary stream to net.Conn.
type wsConn struct {
	net.Conn
	readBuf  []byte
	pending  []byte
	readErr  error
	wmu      sync.Mutex
	closeOnce sync.Once
}

func (c *wsConn) Read(p []byte) (int, error) {
	for len(c.readBuf) == 0 {
		if c.readErr != nil {
			return 0, c.readErr
		}
		if err := c.readFrame(); err != nil {
			c.readErr = err
			return 0, err
		}
	}
	n := copy(p, c.readBuf)
	c.readBuf = c.readBuf[n:]
	return n, nil
}

func (c *wsConn) readFrame() error {
	// Pull exactly from the wire; pending (handshake leftovers) is consumed first.
	var hdr [2]byte
	if err := c.readFull(hdr[:]); err != nil {
		return err
	}
	fin := hdr[0]&0x80 != 0
	opcode := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := int(hdr[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if err := c.readFull(ext[:]); err != nil {
			return err
		}
		length = int(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if err := c.readFull(ext[:]); err != nil {
			return err
		}
		length = int(binary.BigEndian.Uint64(ext[:]))
	}
	var mask [4]byte
	if masked {
		if err := c.readFull(mask[:]); err != nil {
			return err
		}
	}
	payload := make([]byte, length)
	if length > 0 {
		if err := c.readFull(payload); err != nil {
			return err
		}
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}

	switch opcode {
	case 0x0, 0x1, 0x2: // continuation / text / binary
		if !fin {
			// Accumulate fragments; the caller loops until data is available.
			c.readBuf = append(c.readBuf, payload...)
			return c.readFrame()
		}
		c.readBuf = append(c.readBuf, payload...)
		return nil
	case 0x8: // close
		if len(payload) > 0 {
			return fmt.Errorf("ws: closed by peer: %q", string(payload))
		}
		return io.EOF
	case 0x9: // ping -> pong
		_ = c.writeFrame(0xA, payload)
		return nil
	case 0xA: // pong
		return nil
	default:
		return nil
	}
}

func (c *wsConn) readFull(buf []byte) error {
	if len(c.pending) > 0 {
		n := copy(buf, c.pending)
		c.pending = c.pending[n:]
		if n == len(buf) {
			return nil
		}
		buf = buf[n:]
	}
	_, err := io.ReadFull(c.Conn, buf)
	return err
}

func (c *wsConn) Write(p []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	written := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > 32*1024 {
			chunk = chunk[:32*1024]
		}
		if err := c.writeFrame(0x2, chunk); err != nil {
			return written, err
		}
		written += len(chunk)
		p = p[len(chunk):]
	}
	return written, nil
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	var hdr [14]byte
	hdr[0] = 0x80 | opcode
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	n := 2
	if l := len(payload); l < 126 {
		hdr[1] = 0x80 | byte(l)
	} else if l <= 0xffff {
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(l))
		n = 4
	} else {
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(l))
		n = 10
	}
	copy(hdr[n:n+4], mask[:])
	n += 4

	frame := make([]byte, n+len(payload))
	copy(frame, hdr[:n])
	for i, b := range payload {
		frame[n+i] = b ^ mask[i%4]
	}
	_, err := c.Conn.Write(frame)
	return err
}

func (c *wsConn) Close() error {
	c.closeOnce.Do(func() {
		_ = c.writeFrame(0x8, nil)
	})
	return c.Conn.Close()
}
