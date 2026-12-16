package handler

import (
	"bytes"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// TestLocalMeshServiceKind：fake-IP 还原出的 domain 永远不是本地 mesh 服务；
// 只有地址形态的 VIP / 控制台 LIP / 节点 subnet 才本地服务。
func TestLocalMeshServiceKind(t *testing.T) {
	_, meshSubnet, err := net.ParseCIDR("198.51.100.0/24")
	if err != nil {
		t.Fatalf("parse subnet: %v", err)
	}
	h := NewConnectionHandler(ConnectionHandlerConfig{
		LocalMeshVIPs:    map[string]bool{"198.51.100.1": true},
		LocalConsoleAddr: "198.51.100.9",
		IsMeshIP: func(ip net.IP) bool {
			return meshSubnet.Contains(ip)
		},
	})

	cases := []struct {
		name   string
		dst    string
		domain string
		want   string
	}{
		{"fake-IP restored domain is never local", "198.51.100.158", "example.com", ""},
		{"fake-IP domain beats VIP match", "198.51.100.1", "example.com", ""},
		{"address-form node subnet", "198.51.100.158", "", "subnet"},
		{"address-form VIP", "198.51.100.1", "", "vip"},
		{"address-form console LIP", "198.51.100.9", "", "console"},
		{"non-mesh address", "203.0.113.10", "", ""},
	}
	for _, tc := range cases {
		if got := h.localMeshServiceKind(tc.dst, tc.domain); got != tc.want {
			t.Fatalf("%s: kind(%s, %q) = %q, want %q", tc.name, tc.dst, tc.domain, got, tc.want)
		}
	}
}

type relayTestAddr string

func (a relayTestAddr) Network() string { return "test" }
func (a relayTestAddr) String() string  { return string(a) }

// relayTestConn feeds readData to the reader and discards writes. A conn with
// no readData waits until expectWrite bytes have been written before returning
// EOF, so relay does not close it while the data direction is still copying.
type relayTestConn struct {
	readData    []byte
	readPos     int
	expectWrite int

	mu           sync.Mutex
	readBufSizes []int
	writeSizes   []int
	written      int
	closed       bool
}

func (c *relayTestConn) Read(p []byte) (int, error) {
	if len(c.readData) == 0 {
		deadline := time.Now().Add(3 * time.Second)
		for {
			c.mu.Lock()
			w := c.written
			c.mu.Unlock()
			if w >= c.expectWrite || time.Now().After(deadline) {
				return 0, io.EOF
			}
			time.Sleep(time.Millisecond)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readBufSizes = append(c.readBufSizes, len(p))
	if c.readPos >= len(c.readData) {
		return 0, io.EOF
	}
	n := copy(p, c.readData[c.readPos:])
	c.readPos += n
	return n, nil
}

func (c *relayTestConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, io.ErrClosedPipe
	}
	c.writeSizes = append(c.writeSizes, len(p))
	c.written += len(p)
	return len(p), nil
}

func (c *relayTestConn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}

func (c *relayTestConn) LocalAddr() net.Addr            { return relayTestAddr("local") }
func (c *relayTestConn) RemoteAddr() net.Addr           { return relayTestAddr("remote") }
func (*relayTestConn) SetDeadline(time.Time) error      { return nil }
func (*relayTestConn) SetReadDeadline(time.Time) error  { return nil }
func (*relayTestConn) SetWriteDeadline(time.Time) error { return nil }

// TestRelayCopiesInBoundedChunks pins the relay copy size. A 32 KiB step can
// block longer than an upstream 10 s send_timeout once the inner TCP cwnd
// collapses, which stops target reads for the whole write.
func TestRelayCopiesInBoundedChunks(t *testing.T) {
	if relayCopyBufSize > 8*1024 {
		t.Fatalf("relayCopyBufSize=%d is too large for a collapsed-cwnd link", relayCopyBufSize)
	}
	payload := bytes.Repeat([]byte("x"), 10000)
	target := &relayTestConn{readData: payload}
	conn := &relayTestConn{expectWrite: len(payload)}

	relay(conn, target)

	conn.mu.Lock()
	written := conn.written
	conn.mu.Unlock()
	if written != len(payload) {
		t.Fatalf("copied %d bytes, want %d", written, len(payload))
	}
	conn.mu.Lock()
	writeSizes := append([]int(nil), conn.writeSizes...)
	conn.mu.Unlock()
	for _, n := range writeSizes {
		if n > relayCopyBufSize {
			t.Fatalf("inner write %d exceeds relayCopyBufSize %d", n, relayCopyBufSize)
		}
	}
	if len(writeSizes) < 3 {
		t.Fatalf("inner write split into %d calls, want >=3 at %d-byte steps", len(writeSizes), relayCopyBufSize)
	}

	target.mu.Lock()
	sizes := append([]int(nil), target.readBufSizes...)
	target.mu.Unlock()
	if len(sizes) == 0 {
		t.Fatal("target was never read")
	}
	for _, n := range sizes {
		if n > relayReadAheadChunk {
			t.Fatalf("target read buffer %d exceeds read-ahead chunk %d", n, relayReadAheadChunk)
		}
	}
}

// stallingWriteConn blocks the first Write until release is closed and then
// accepts everything, so the test can observe how far the reader ran ahead.
type stallingWriteConn struct {
	release chan struct{}
	first   chan struct{}
	once    sync.Once

	mu      sync.Mutex
	written int
	closed  bool
}

func (c *stallingWriteConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.first) })
	<-c.release
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, io.ErrClosedPipe
	}
	c.written += len(p)
	return len(p), nil
}

func (c *stallingWriteConn) Read([]byte) (int, error) { return 0, io.EOF }
func (c *stallingWriteConn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}
func (c *stallingWriteConn) LocalAddr() net.Addr            { return relayTestAddr("local") }
func (c *stallingWriteConn) RemoteAddr() net.Addr           { return relayTestAddr("remote") }
func (*stallingWriteConn) SetDeadline(time.Time) error      { return nil }
func (*stallingWriteConn) SetReadDeadline(time.Time) error  { return nil }
func (*stallingWriteConn) SetWriteDeadline(time.Time) error { return nil }

// TestRelayReadAheadQueuesWhileWriterStalls pins the read-ahead behavior: a
// blocked inner write must not stop the target reader at relayCopyBufSize.
func TestRelayReadAheadQueuesWhileWriterStalls(t *testing.T) {
	payload := bytes.Repeat([]byte("y"), 1024*1024)
	src := &relayTestConn{readData: payload}
	dst := &stallingWriteConn{release: make(chan struct{}), first: make(chan struct{})}

	go relayReadAhead(dst, src, "test")

	select {
	case <-dst.first:
	case <-time.After(2 * time.Second):
		t.Fatal("writer never started")
	}
	time.Sleep(50 * time.Millisecond)
	src.mu.Lock()
	readBefore := src.readPos
	src.mu.Unlock()
	close(dst.release)

	deadline := time.Now().Add(3 * time.Second)
	for {
		dst.mu.Lock()
		written := dst.written
		dst.mu.Unlock()
		if written == len(payload) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("delivered %d of %d bytes", written, len(payload))
		}
		time.Sleep(2 * time.Millisecond)
	}
	if readBefore <= 2*relayCopyBufSize {
		t.Fatalf("reader only reached %d bytes before the writer unblocked; read-ahead did not queue", readBefore)
	}
}
