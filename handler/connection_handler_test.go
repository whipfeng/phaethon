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
// 只有地址形态的 VIP / 控制台 LIP / 本节点 subnet 才本地服务。别的节点的
// mesh 地址即使落到本机，也不能由本机控制台受理。
func TestLocalMeshServiceKind(t *testing.T) {
	_, meshSubnet, err := net.ParseCIDR("198.51.100.0/24")
	if err != nil {
		t.Fatalf("parse subnet: %v", err)
	}
	_, peerSubnet, err := net.ParseCIDR("203.0.113.0/24")
	if err != nil {
		t.Fatalf("parse peer subnet: %v", err)
	}
	h := NewConnectionHandler(ConnectionHandlerConfig{
		LocalMeshVIPs:    map[string]bool{"198.51.100.1": true},
		LocalConsoleAddr: "198.51.100.9",
		// Mesh-internal routing covers every node subnet...
		IsMeshIP: func(ip net.IP) bool {
			return meshSubnet.Contains(ip) || peerSubnet.Contains(ip)
		},
		// ...but only our own subnet may be terminated locally.
		IsLocalSubnetIP: func(ip net.IP) bool {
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
		{"peer subnet address is not local", "203.0.113.10", "", ""},
		{"non-mesh address", "192.0.2.10", "", ""},
	}
	for _, tc := range cases {
		if got := h.localMeshServiceKind(tc.dst, tc.domain); got != tc.want {
			t.Fatalf("%s: kind(%s, %q) = %q, want %q", tc.name, tc.dst, tc.domain, got, tc.want)
		}
	}
}

// mesh 网段内但没有 owner 路由（对端离线/未知）必须直接拒绝，不能落到代理规则。
func TestUnroutableMeshDst(t *testing.T) {
	_, netCIDR, err := net.ParseCIDR("100.64.0.0/10")
	if err != nil {
		t.Fatalf("parse mesh network: %v", err)
	}
	routed := map[string]bool{"100.64.1.9": true}
	h := NewConnectionHandler(ConnectionHandlerConfig{
		MeshNetwork: netCIDR,
		IsMeshIP:    func(ip net.IP) bool { return routed[ip.String()] },
	})
	if !h.isUnroutableMeshDst("100.64.2.9", "") {
		t.Fatal("offline peer LIP must be rejected")
	}
	if h.isUnroutableMeshDst("100.64.1.9", "") {
		t.Fatal("routed peer address must not be rejected")
	}
	if h.isUnroutableMeshDst("203.0.113.10", "") {
		t.Fatal("non-mesh address must not be rejected")
	}
	if h.isUnroutableMeshDst("100.64.2.9", "example.com") {
		t.Fatal("domain target must not be rejected")
	}

	// Known mesh subnet (owner route exists in route trie) but currently no
	// usable next hop: must also be rejected before MeshDial.
	hUnreachable := NewConnectionHandler(ConnectionHandlerConfig{
		MeshNetwork: netCIDR,
		IsMeshIP:    func(ip net.IP) bool { return routed[ip.String()] },
		IsMeshUnreachable: func(ip net.IP) bool {
			return ip.String() == "100.64.1.9"
		},
	})
	if !hUnreachable.isUnroutableMeshDst("100.64.1.9", "") {
		t.Fatal("mesh subnet without next hop must be rejected")
	}
}

func TestRelayLimiterRejectsWhenFull(t *testing.T) {
	old := relaySlots
	relaySlots = newRelayLimiter(2)
	defer func() { relaySlots = old }()

	if !relaySlots.tryAcquire() || !relaySlots.tryAcquire() {
		t.Fatal("first two slots must be acquired")
	}
	if relaySlots.tryAcquire() {
		t.Fatal("slot beyond max must be rejected")
	}
	relaySlots.release()
	if !relaySlots.tryAcquire() {
		t.Fatal("released slot must be reusable")
	}
}

func TestHandleTCPConnRejectsAtRelayLimit(t *testing.T) {
	old := relaySlots
	relaySlots = newRelayLimiter(1)
	defer func() { relaySlots = old }()
	if !relaySlots.tryAcquire() {
		t.Fatal("setup acquire failed")
	}

	h := NewConnectionHandler(ConnectionHandlerConfig{})
	conn := &relayTestConn{}
	done := make(chan struct{})
	go func() {
		h.HandleTCPConn(conn, "192.0.2.10", 12345, "203.0.113.10", 443, "TUN", nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("HandleTCPConn did not reject when relay limit was reached")
	}
	conn.mu.Lock()
	closed := conn.closed
	conn.mu.Unlock()
	if !closed {
		t.Fatal("rejected connection must be closed")
	}
}

func TestRelayIdleTimeoutClosesBoth(t *testing.T) {
	oldTimeout, oldPoll := relayIdleTimeout, relayIdlePollInterval
	relayIdleTimeout = 50 * time.Millisecond
	relayIdlePollInterval = 10 * time.Millisecond
	defer func() {
		relayIdleTimeout = oldTimeout
		relayIdlePollInterval = oldPoll
	}()

	c1, c2 := net.Pipe()
	t1, t2 := net.Pipe()
	defer c2.Close()
	defer t2.Close()
	done := make(chan struct{})
	go func() {
		relay(c1, t1)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("idle relay was not closed")
	}
}

// 内建 SSH/控制台/E2E 只在控制台 LIP 上暴露；本机其它地址（VIP/GIP/hostIP）
// 即使归属本地，也不能冒充内建服务。
func TestBuiltinServiceOnlyOnConsoleLIP(t *testing.T) {
	h := NewConnectionHandler(ConnectionHandlerConfig{LocalConsoleAddr: "198.51.100.9"})
	if !h.servesBuiltinService("198.51.100.9") {
		t.Fatal("console LIP must expose built-in services")
	}
	for _, addr := range []string{"198.51.100.1", "198.51.100.2", "198.51.100.3", "198.51.100.10", "203.0.113.9"} {
		if h.servesBuiltinService(addr) {
			t.Fatalf("%s must not expose built-in services", addr)
		}
	}
	empty := NewConnectionHandler(ConnectionHandlerConfig{})
	if empty.servesBuiltinService("198.51.100.9") {
		t.Fatal("handler without console LIP must not serve built-ins")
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
	target.mu.Lock()
	sizes := append([]int(nil), target.readBufSizes...)
	target.mu.Unlock()
	if len(sizes) == 0 {
		t.Fatal("target was never read")
	}
	for _, n := range sizes {
		if n > relayCopyBufSize {
			t.Fatalf("target read buffer %d exceeds relayCopyBufSize %d", n, relayCopyBufSize)
		}
	}
	if len(sizes) < 3 {
		t.Fatalf("target read %d times, want >=3 for a 10000-byte payload at %d-byte steps", len(sizes), relayCopyBufSize)
	}
}
