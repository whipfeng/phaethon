package dialer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"phaethon/config"
	"phaethon/frame"
	"phaethon/util"
)

const (
	HeaderConnectionID = "X-I"
	HeaderTargetHost   = "X-H"
	HeaderTargetPort   = "X-P"
	HeaderContentSeq   = "X-S"
	HeaderCommand      = "X-C"
	HeaderWaitTime     = "X-W"      // v0.2.0: client-controlled wait time
	HeaderBatchSeq     = "X-B"      // v0.2.0: server-assigned data-batch sequence
	HeaderBatchSeqBase = "X-B0"     // first X-B of the current request set
	HeaderStream       = "X-Stream" // persistent chunked GET: length-prefixed batch stream
	// HeaderMeshLeg addresses a MESH data leg by the passive link's Seq. A
	// request carrying X-L is a data-leg POST/GET, not a target dial and not a
	// HEAD channel request; there is no separate establishment step.
	HeaderMeshLeg = "X-L"
	// HeaderMeshLegGen identifies the active request set. The passive side resets
	// its X-S reorder base when the generation changes, so a reopened request set
	// never waits out a hole left by the previous one.
	HeaderMeshLegGen = "X-G"
	// HeaderMeshLegWant (X-N) is the passive side's suggestion for how many GET
	// requests to keep in flight. It is "batches queued but not yet taken by a
	// GET + 1": the queued work plus one idle waiter. Sent on every successful
	// GET response, empty polls included.
	HeaderMeshLegWant = "X-N"
	// HeaderMeshLegGenBase carries the first X-S of the request set. Concurrent
	// POSTs of one set can arrive out of order; the passive side must reset to
	// the set's first sequence, not to whichever POST happened to land first.
	HeaderMeshLegGenBase = "X-G0"
)

// HTunnelDialer connects through an HTTP tunnel proxy
type HTunnelDialer struct {
	BaseDialer
}

// MaxDialTimeout 声明 h_tunnel 建连的最坏耗时。
// 拨号内部最多串行执行 3 次 HTTP HEAD（每次 10s 超时），健康检查必须给足
// 预算，否则"慢但健康"的链路会被统一的 5s 默认阈值误判为故障。
func (d *HTunnelDialer) MaxDialTimeout() time.Duration {
	return 35 * time.Second
}

// ServerAddr returns the effective host:port for the h_tunnel server.
// If Server is empty, extracts from URL field.
func (d *HTunnelDialer) ServerAddr() (string, int) {
	if d.Proxy.Server != "" {
		return d.Proxy.Server, d.Proxy.Port
	}
	if d.Proxy.URL != "" {
		if u, err := url.Parse(d.Proxy.URL); err == nil {
			host := u.Hostname()
			if host != "" {
				port := d.Proxy.Port
				if portStr := u.Port(); portStr != "" {
					if p, err := strconv.Atoi(portStr); err == nil {
						port = p
					}
				} else if u.Scheme == "https" {
					port = 443
				} else {
					port = 80
				}
				return host, port
			}
		}
	}
	return d.Proxy.Server, d.Proxy.Port
}

// NewHTunnelHTTPClient creates an http.Client that dials through proxy.Next
// when a proxy chain is configured.
func NewHTunnelHTTPClient(proxy *config.Proxy) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			// Connection pool tuned for concurrent POSTs and GETs on the same
			// host (16 concurrent POSTs + 16 concurrent GETs = 32 connections).
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     120 * time.Second,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				nextType := "nil"
				if proxy.Next != nil {
					nextType = proxy.Next.Type
				}
				if proxy.Next != nil && proxy.Next.Type != config.ProxyDIRECT {
					d := &HTunnelDialer{BaseDialer: BaseDialer{Proxy: proxy}}
					server, port := d.ServerAddr()
					util.LogModuleDebug("htunnel", "chaining via %s to %s:%d (URL addr=%s)", proxy.Name, nextType, server, port, addr)
					return dialWithContext(ctx, NewDialer(proxy.Next), server, port)
				}
				util.LogModuleDebug("htunnel", "direct to URL addr=%s (server=%s:%d, next=%s)", proxy.Name, addr, proxy.Server, proxy.Port, nextType)
				return DialRouteAwareContext(ctx, network, addr)
			},
		},
	}
}

// htunnelClientSig identifies the routing configuration a client was built for.
type htunnelClientSig struct {
	server string
	port   int
	url    string
	next   *config.Proxy
}

type htunnelClientEntry struct {
	sig    htunnelClientSig
	client *http.Client
}

// htunnelSharedClients caches one http.Client per proxy so concurrent lanes
// (control POST, data POST, long-poll GET) share the connection pool instead
// of building a fresh TCP+TLS handshake per connection.
var htunnelSharedClients sync.Map // proxy name -> *htunnelClientEntry

// sharedHTunnelClient returns the cached client for proxy, rebuilding it when
// the routing signature (server/port/url/Next) changed.
func sharedHTunnelClient(proxy *config.Proxy) *http.Client {
	sig := htunnelClientSig{server: proxy.Server, port: proxy.Port, url: proxy.URL, next: proxy.Next}
	if v, ok := htunnelSharedClients.Load(proxy.Name); ok {
		if e, ok := v.(*htunnelClientEntry); ok && e.sig == sig {
			return e.client
		}
	}
	client := NewHTunnelHTTPClient(proxy)
	htunnelSharedClients.Store(proxy.Name, &htunnelClientEntry{sig: sig, client: client})
	return client
}

func (d *HTunnelDialer) Dial(dstAddr string, dstPort int) (net.Conn, error) {
	// If this proxy is configured as a reverse channel, obtain from registry
	if conn, err := d.TryReverse(); err != nil {
		return nil, fmt.Errorf("htunnel: %w", err)
	} else if conn != nil {
		return conn, nil
	}

	return d.dialHTWithFallback(context.Background(), dstAddr, dstPort)
}

// dialHTunnel establishes an HTTP tunnel connection with the specified command.
func (d *HTunnelDialer) dialHTunnel(cmd string, dstAddr string, dstPort int) (net.Conn, error) {
	proxy := d.Proxy
	crypto := util.NewHTunnelCrypto(proxy.Password)

	encHost := crypto.SealHeader(dstAddr)
	encPort := crypto.SealHeader(strconv.Itoa(dstPort))

	connSeq := 0

	// Step 1: Request connection ID (URL format matches Java: url + "//" + connSeq)
	req, _ := http.NewRequest("HEAD", fmt.Sprintf("%s//%d", proxy.URL, connSeq), nil)
	req.Header.Set(HeaderTargetHost, encHost)
	req.Header.Set(HeaderTargetPort, encPort)
	req.Header.Set(HeaderContentSeq, strconv.Itoa(connSeq))
	req.Header.Set(HeaderCommand, cmd)
	connSeq++

	client := sharedHTunnelClient(proxy)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("htunnel: connection request fail: %w", err)
	}
	resp.Body.Close()
	cancel()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("htunnel: connection request status: %d", resp.StatusCode)
	}
	connectionID := resp.Header.Get(HeaderConnectionID)
	if connectionID == "" {
		return nil, fmt.Errorf("htunnel: no connection ID returned")
	}

	// Step 2: Push connection (URL format matches Java: url + "/" + connectionId + "/" + connSeq)
	req, _ = http.NewRequest("HEAD", fmt.Sprintf("%s/%s/%d", proxy.URL, connectionID, connSeq), nil)
	req.Header.Set(HeaderConnectionID, connectionID)
	req.Header.Set(HeaderContentSeq, strconv.Itoa(connSeq))
	connSeq++

	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	resp, err = client.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("htunnel: push connect fail: %w", err)
	}
	resp.Body.Close()
	cancel()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("htunnel: push connect status: %d", resp.StatusCode)
	}

	// Step 3: Ack connection
	req, _ = http.NewRequest("HEAD", fmt.Sprintf("%s/%s/%d", proxy.URL, connectionID, connSeq), nil)
	req.Header.Set(HeaderConnectionID, connectionID)
	req.Header.Set(HeaderContentSeq, strconv.Itoa(connSeq))
	connSeq++

	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	resp, err = client.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("htunnel: ack connect fail: %w", err)
	}
	resp.Body.Close()
	cancel()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("htunnel: ack connect status: %d", resp.StatusCode)
	}

	util.LogModuleDebug("htunnel", "Connecting %s:%d via %s (connectionID=%s, cmd=%s)", proxy.Name, d.ConnIDStr(), dstAddr, dstPort, proxy.URL, connectionID, cmd)

	conn := &htunnelConn{
		proxy:        proxy,
		connectionID: connectionID,
		client:       client,
		connSeq:      connSeq,
		closed:       make(chan struct{}),
		crypto:       util.NewHTunnelCrypto(proxy.Password),
	}

	// Start heartbeat loop
	go conn.heartbeatLoop()

	return conn, nil
}

// DialControl establishes a control connection to the registry through this HTunnel proxy.
// The proxy server IS the registry: it connects to proxy.Server with BIND PORT=1.
func (d *HTunnelDialer) DialControl() (net.Conn, error) {
	r, err := bindToBase(d.Proxy, BindModeControl, "")
	if err != nil {
		return nil, err
	}
	return r.Conn, nil
}

// DialP2P establishes a P2P connection through this HTunnel proxy. The
// BindStrategy owns the handshake (v2 MESH direct or v1 BIND stream) and
// selects the per-proxy carrier (HTTP vs WebSocket) internally, so the mesh
// path uses the same polymorphic negotiation as other proxy protocols.
func (d *HTunnelDialer) DialP2P() (frame.FrameTransport, error) {
	r, err := bindToBase(d.Proxy, BindModeP2P, "")
	if err != nil {
		return nil, err
	}
	return r.Frame, nil
}

// DialP2PMeshLeg opens the X-L data leg addressed to the passive link Seq. No
// HEAD and no channel id: the first POST/GET already carries frames. generation
// names this request set so the passive reorder base can be reset on reopen.
func (d *HTunnelDialer) DialP2PMeshLeg(seq uint16, generation uint64, nextWriteSeq func() uint64) (frame.FrameTransport, error) {
	return dialHTMeshLeg(d.Proxy, seq, generation, nextWriteSeq)
}

// DialReverse establishes a reverse data connection through this HTunnel proxy.
// It connects to proxy.Server with BIND PORT=0 to match with a client's BIND.
// dstAddr is the reverse address sent in the BIND request for server validation.
func (d *HTunnelDialer) DialReverse(dstAddr string) (net.Conn, error) {
	r, err := bindToBase(d.Proxy, BindModeData, dstAddr)
	if err != nil {
		return nil, err
	}
	return r.Conn, nil
}

// htunnelConn implements net.Conn over HTTP tunnel
type htunnelConn struct {
	proxy        *config.Proxy
	connectionID string
	client       *http.Client
	connSeq      int
	readSeq      int
	writeSeq     int

	readBuf    []byte
	readOffset int
	readMu     sync.Mutex
	writeMu    sync.Mutex
	seqMu      sync.Mutex

	// AEAD encryption (XChaCha20-Poly1305, nil when no password)
	crypto *util.HTunnelCrypto

	closed    chan struct{}
	closeOnce sync.Once
}

func (c *htunnelConn) Read(b []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()

	// If we have buffered data, return that first
	if c.readOffset < len(c.readBuf) {
		n := copy(b, c.readBuf[c.readOffset:])
		c.readOffset += n
		return n, nil
	}

	// Fetch new data from server
	for {
		select {
		case <-c.closed:
			return 0, io.EOF
		default:
		}

		c.seqMu.Lock()
		c.readSeq++
		readSeq := c.readSeq
		c.seqMu.Unlock()

		url := fmt.Sprintf("%s/%s/%d", c.proxy.URL, c.connectionID, readSeq)
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set(HeaderConnectionID, c.connectionID)
		req.Header.Set(HeaderContentSeq, strconv.Itoa(readSeq))

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		resp, err := c.client.Do(req.WithContext(ctx))
		if err != nil {
			cancel()
			return 0, fmt.Errorf("htunnel: read fail: %w", err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		if err != nil {
			return 0, fmt.Errorf("htunnel: read body fail: %w", err)
		}

		util.LogModuleInfo("htunnel", "connID=%s readSeq=%d: GET → status=%d bodyLen=%d", c.connectionID, readSeq, resp.StatusCode, len(body))
		if resp.StatusCode == 410 {
			util.LogModuleInfo("htunnel", "connID=%s readSeq=%d: 410 → ErrClosedPipe", c.connectionID, readSeq)
			return 0, io.ErrClosedPipe
		}
		if resp.StatusCode == 408 {
			util.LogModuleInfo("htunnel", "connID=%s readSeq=%d: 408 → retry", c.connectionID, readSeq)
			// Timeout, retry
			continue
		}
		if resp.StatusCode != 200 {
			return 0, fmt.Errorf("htunnel: read status: %d", resp.StatusCode)
		}

		if len(body) > 0 {
			if c.crypto.IsEnabled() {
				var err error
				body, err = c.crypto.OpenBody(body)
				if err != nil {
					return 0, fmt.Errorf("htunnel: decrypt fail: %w", err)
				}
			}
			c.readBuf = body
			c.readOffset = 0
			n := copy(b, body)
			c.readOffset = n
			return n, nil
		}
		util.LogModuleInfo("htunnel", "connID=%s readSeq=%d: 200 but empty body → retry", c.connectionID, readSeq)
	}
}

func (c *htunnelConn) Write(b []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	select {
	case <-c.closed:
		return 0, io.ErrClosedPipe
	default:
	}

	data := c.crypto.SealBody(b)

	c.seqMu.Lock()
	c.writeSeq++
	writeSeq := c.writeSeq
	c.seqMu.Unlock()

	url := fmt.Sprintf("%s/%s/%d", c.proxy.URL, c.connectionID, writeSeq)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(data))
	req.Header.Set(HeaderConnectionID, c.connectionID)
	req.Header.Set(HeaderContentSeq, strconv.Itoa(writeSeq))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	resp, err := c.client.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return 0, fmt.Errorf("htunnel: write fail: %w", err)
	}
	resp.Body.Close()
	cancel()

	if resp.StatusCode == 410 {
		return 0, io.ErrClosedPipe
	}
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("htunnel: write status: %d", resp.StatusCode)
	}

	return len(b), nil
}

func (c *htunnelConn) heartbeatLoop() {
	// Initial delay before first heartbeat - must be shorter than server's 30s timeout
	util.LogModuleInfo("htunnel", "heartbeat loop started (proxy=%s, connectionID=%s, connSeq=%d)", c.proxy.Name, c.connectionID, c.connSeq)
	select {
	case <-c.closed:
		return
	case <-time.After(10 * time.Second):
	}

	for {
		select {
		case <-c.closed:
			return
		default:
		}

		c.seqMu.Lock()
		connSeq := c.connSeq
		c.connSeq++
		c.seqMu.Unlock()

		url := fmt.Sprintf("%s/%s/%d", c.proxy.URL, c.connectionID, connSeq)
		req, _ := http.NewRequest("PUT", url, nil)
		req.Header.Set(HeaderConnectionID, c.connectionID)
		req.Header.Set(HeaderContentSeq, strconv.Itoa(connSeq))

		util.LogModuleInfo("htunnel", "heartbeat PUT sending (seq=%d, url=%s)", c.proxy.Name, connSeq, url)
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		resp, err := c.client.Do(req.WithContext(ctx))
		if err != nil {
			cancel()
			util.LogModuleWarn("htunnel", "heartbeat PUT fail (seq=%d): %T %v", c.proxy.Name, connSeq, err, err)
			c.Close()
			return
		}
		resp.Body.Close()
		cancel()

		if resp.StatusCode == 410 {
			util.LogModuleWarn("htunnel", "heartbeat PUT 410 (seq=%d): server closed channel", c.proxy.Name, connSeq)
			c.Close()
			return
		}
		if resp.StatusCode != 200 {
			util.LogModuleWarn("htunnel", "heartbeat PUT status=%d (seq=%d): unexpected", c.proxy.Name, resp.StatusCode, connSeq)
			c.Close()
			return
		}

		timer := time.NewTimer(15 * time.Second)
		select {
		case <-c.closed:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *htunnelConn) Close() error {
	c.closeOnce.Do(func() {
		close(c.closed)

		c.seqMu.Lock()
		connSeq := c.connSeq
		c.connSeq++
		c.seqMu.Unlock()

		url := fmt.Sprintf("%s/%s/%d", c.proxy.URL, c.connectionID, connSeq)
		req, _ := http.NewRequest("DELETE", url, nil)
		req.Header.Set(HeaderConnectionID, c.connectionID)
		req.Header.Set(HeaderContentSeq, strconv.Itoa(connSeq))

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		resp, err := c.client.Do(req.WithContext(ctx))
		if err == nil {
			resp.Body.Close()
		}
		cancel()
	})
	return nil
}

func (c *htunnelConn) LocalAddr() net.Addr                { return &net.TCPAddr{} }
func (c *htunnelConn) RemoteAddr() net.Addr               { return &net.TCPAddr{} }
func (c *htunnelConn) SetDeadline(t time.Time) error      { return nil }
func (c *htunnelConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *htunnelConn) SetWriteDeadline(t time.Time) error { return nil }

func (c *htunnelConn) CloseWrite() error {
	return nil
}

// ---------------------------------------------------------------------------
// UDP support for h_tunnel
// ---------------------------------------------------------------------------

func (d *HTunnelDialer) DialPacket() (net.PacketConn, error) {
	proxy := d.Proxy
	crypto := util.NewHTunnelCrypto(proxy.Password)

	encHost := crypto.SealHeader("0.0.0.0")
	encPort := crypto.SealHeader("0")
	connSeq := 0

	// Step 1: Request connection ID with UDP command
	req, _ := http.NewRequest("HEAD", fmt.Sprintf("%s//%d", proxy.URL, connSeq), nil)
	req.Header.Set(HeaderTargetHost, encHost)
	req.Header.Set(HeaderTargetPort, encPort)
	req.Header.Set(HeaderContentSeq, strconv.Itoa(connSeq))
	req.Header.Set(HeaderCommand, "UDP")
	connSeq++

	client := sharedHTunnelClient(proxy)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("htunnel-udp: connection request fail: %w", err)
	}
	resp.Body.Close()
	cancel()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("htunnel-udp: connection request status: %d", resp.StatusCode)
	}
	connectionID := resp.Header.Get(HeaderConnectionID)
	if connectionID == "" {
		return nil, fmt.Errorf("htunnel-udp: no connection ID returned")
	}

	// Step 2: Push connection
	req, _ = http.NewRequest("HEAD", fmt.Sprintf("%s/%s/%d", proxy.URL, connectionID, connSeq), nil)
	req.Header.Set(HeaderConnectionID, connectionID)
	req.Header.Set(HeaderContentSeq, strconv.Itoa(connSeq))
	connSeq++

	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	resp, err = client.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("htunnel-udp: push connect fail: %w", err)
	}
	resp.Body.Close()
	cancel()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("htunnel-udp: push connect status: %d", resp.StatusCode)
	}

	// Step 3: Ack connection
	req, _ = http.NewRequest("HEAD", fmt.Sprintf("%s/%s/%d", proxy.URL, connectionID, connSeq), nil)
	req.Header.Set(HeaderConnectionID, connectionID)
	req.Header.Set(HeaderContentSeq, strconv.Itoa(connSeq))
	connSeq++

	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	resp, err = client.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("htunnel-udp: ack connect fail: %w", err)
	}
	resp.Body.Close()
	cancel()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("htunnel-udp: ack connect status: %d", resp.StatusCode)
	}

	util.LogModuleDebug("htunnel", "UDP ASSOCIATE via %s (connectionID=%s)", proxy.Name, d.ConnIDStr(), proxy.URL, connectionID)

	conn := &htunnelPacketConn{
		proxy:        proxy,
		connectionID: connectionID,
		client:       client,
		connSeq:      connSeq,
		closed:       make(chan struct{}),
		crypto:       util.NewHTunnelCrypto(proxy.Password),
	}

	// Start heartbeat loop for NAT keepalive
	go conn.heartbeatLoop()

	return conn, nil
}

// htunnelPacketConn implements net.PacketConn over h_tunnel.
type htunnelPacketConn struct {
	proxy        *config.Proxy
	connectionID string
	client       *http.Client
	connSeq      int
	readSeq      int
	writeSeq     int

	readMu  sync.Mutex
	writeMu sync.Mutex
	seqMu   sync.Mutex

	crypto *util.HTunnelCrypto

	closed    chan struct{}
	closeOnce sync.Once
}

func (c *htunnelPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()

	for {
		select {
		case <-c.closed:
			return 0, nil, io.EOF
		default:
		}

		c.seqMu.Lock()
		c.readSeq++
		readSeq := c.readSeq
		c.seqMu.Unlock()

		url := fmt.Sprintf("%s/%s/%d", c.proxy.URL, c.connectionID, readSeq)
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set(HeaderConnectionID, c.connectionID)
		req.Header.Set(HeaderContentSeq, strconv.Itoa(readSeq))

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		resp, err := c.client.Do(req.WithContext(ctx))
		if err != nil {
			cancel()
			return 0, nil, fmt.Errorf("htunnel-udp: read fail: %w", err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		if err != nil {
			return 0, nil, fmt.Errorf("htunnel-udp: read body fail: %w", err)
		}

		if resp.StatusCode == 410 {
			return 0, nil, io.ErrClosedPipe
		}
		if resp.StatusCode == 408 {
			continue
		}
		if resp.StatusCode != 200 {
			return 0, nil, fmt.Errorf("htunnel-udp: read status: %d", resp.StatusCode)
		}

		if len(body) == 0 {
			continue
		}

		if c.crypto.IsEnabled() {
			var err error
			body, err = c.crypto.OpenBody(body)
			if err != nil {
				continue
			}
		}

		srcAddr, data, err := util.ParseUDPAddrHeader(body)
		if err != nil {
			continue
		}

		n := copy(b, data)
		return n, srcAddr, nil
	}
}

func (c *htunnelPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	select {
	case <-c.closed:
		return 0, io.ErrClosedPipe
	default:
	}

	header, err := util.BuildUDPAddrHeader(addr)
	if err != nil {
		return 0, fmt.Errorf("htunnel-udp: build addr header fail: %w", err)
	}

	combined := make([]byte, len(header)+len(b))
	copy(combined, header)
	copy(combined[len(header):], b)
	data := c.crypto.SealBody(combined)

	c.seqMu.Lock()
	c.writeSeq++
	writeSeq := c.writeSeq
	c.seqMu.Unlock()

	url := fmt.Sprintf("%s/%s/%d", c.proxy.URL, c.connectionID, writeSeq)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(data))
	req.Header.Set(HeaderConnectionID, c.connectionID)
	req.Header.Set(HeaderContentSeq, strconv.Itoa(writeSeq))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	resp, err := c.client.Do(req.WithContext(ctx))
	if err != nil {
		cancel()
		return 0, fmt.Errorf("htunnel-udp: write fail: %w", err)
	}
	resp.Body.Close()
	cancel()

	if resp.StatusCode == 410 {
		return 0, io.ErrClosedPipe
	}
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("htunnel-udp: write status: %d", resp.StatusCode)
	}

	return len(b), nil
}

func (c *htunnelPacketConn) heartbeatLoop() {
	// Initial delay before first heartbeat - must be shorter than server's 30s timeout
	select {
	case <-c.closed:
		return
	case <-time.After(10 * time.Second):
	}

	for {
		select {
		case <-c.closed:
			return
		default:
		}

		c.seqMu.Lock()
		connSeq := c.connSeq
		c.connSeq++
		c.seqMu.Unlock()

		url := fmt.Sprintf("%s/%s/%d", c.proxy.URL, c.connectionID, connSeq)
		req, _ := http.NewRequest("PUT", url, nil)
		req.Header.Set(HeaderConnectionID, c.connectionID)
		req.Header.Set(HeaderContentSeq, strconv.Itoa(connSeq))

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		resp, err := c.client.Do(req.WithContext(ctx))
		if err != nil {
			cancel()
			util.LogModuleWarn("htunnel", "UDP heartbeat PUT fail (seq=%d): %T %v", c.proxy.Name, connSeq, err, err)
			c.Close()
			return
		}
		resp.Body.Close()
		cancel()

		if resp.StatusCode == 410 {
			util.LogModuleWarn("htunnel", "UDP heartbeat PUT 410 (seq=%d): server closed channel", c.proxy.Name, connSeq)
			c.Close()
			return
		}
		if resp.StatusCode != 200 {
			util.LogModuleWarn("htunnel", "UDP heartbeat PUT status=%d (seq=%d): unexpected", c.proxy.Name, resp.StatusCode, connSeq)
			c.Close()
			return
		}

		timer := time.NewTimer(15 * time.Second)
		select {
		case <-c.closed:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *htunnelPacketConn) Close() error {
	c.closeOnce.Do(func() {
		close(c.closed)

		c.seqMu.Lock()
		connSeq := c.connSeq
		c.connSeq++
		c.seqMu.Unlock()

		url := fmt.Sprintf("%s/%s/%d", c.proxy.URL, c.connectionID, connSeq)
		req, _ := http.NewRequest("DELETE", url, nil)
		req.Header.Set(HeaderConnectionID, c.connectionID)
		req.Header.Set(HeaderContentSeq, strconv.Itoa(connSeq))

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		resp, err := c.client.Do(req.WithContext(ctx))
		if err == nil {
			resp.Body.Close()
		}
		cancel()
	})
	return nil
}

func (c *htunnelPacketConn) LocalAddr() net.Addr                { return &net.UDPAddr{} }
func (c *htunnelPacketConn) SetDeadline(t time.Time) error      { return nil }
func (c *htunnelPacketConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *htunnelPacketConn) SetWriteDeadline(t time.Time) error { return nil }
