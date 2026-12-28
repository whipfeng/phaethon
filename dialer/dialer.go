package dialer

import (
	"context"
	"fmt"
	"net"
	"phaethon/config"
	"phaethon/frame"
	"phaethon/mesh"
	"phaethon/reverse"
	"phaethon/util"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Global UDP ephemeral port range.
// Set by main() after config load. Default 0 means use OS-assigned ports.
var (
	globalUDPPortMin int = 0 // 0 = OS default
	globalUDPPortMax int = 0
	lastUDPPort      int = 0 // last allocated port within range, for round-robin
)

// SetUDPPortRange sets the global UDP ephemeral port range.
// Call from main() after loading config. Values of 0 mean use OS default.
func SetUDPPortRange(min, max int) {
	if min > 0 && max >= min {
		globalUDPPortMin = min
		globalUDPPortMax = max
	}
}

// ListenUDP creates a UDP listener with optional port range control.
// If a port range is configured via SetUDPPortRange, tries each port in sequence,
// skipping occupied ones. Falls back to OS default if range is not configured.
func ListenUDP() (net.PacketConn, error) {
	return ListenUDPWithAddr("0.0.0.0")
}

// ListenUDPWithAddr creates a UDP listener bound to the given network address
// with optional port range control.
func ListenUDPWithAddr(network string) (net.PacketConn, error) {
	if globalUDPPortMin == 0 || globalUDPPortMax == 0 {
		// No port range configured — try OS-assigned port with retries.
		// Windows may return WSAEACCES (10013) for :0 under load or
		// when ephemeral ports are temporarily exhausted.
		var err error
		for i := 0; i < 5; i++ {
			conn, err := net.ListenUDP("udp", nil)
			if err == nil {
				return conn, nil
			}
			time.Sleep(time.Duration(i+1) * time.Millisecond)
		}
		return nil, fmt.Errorf("listen udp :0 failed after 5 attempts: %w", err)
	}

	start := globalUDPPortMin
	if lastUDPPort >= globalUDPPortMin && lastUDPPort < globalUDPPortMax {
		start = lastUDPPort + 1
	}
	for offset := 0; offset <= globalUDPPortMax-globalUDPPortMin; offset++ {
		port := start + offset
		if port > globalUDPPortMax {
			port = globalUDPPortMin + (port - globalUDPPortMax - 1)
		}
		conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP(network), Port: port})
		if err == nil {
			lastUDPPort = port
			return conn, err
		}
	}
	return nil, fmt.Errorf("no available UDP port in range %d-%d", globalUDPPortMin, globalUDPPortMax)
}

// ListenUDPBound is ListenUDP pinned to the physical interface. The P2P UDP
// leg's passive socket must not be routed back into the TUN: the peer's
// control-plane address may be covered by the split-tunnel routes, which would
// re-encapsulate the leg's own datagrams into the mesh.
func ListenUDPBound() (net.PacketConn, error) {
	bc := GetGlobalBindContext()
	if bc == nil {
		return ListenUDP()
	}
	lc := net.ListenConfig{Control: func(network, address string, c syscall.RawConn) error {
		return bc.BindSocket(c, nil)
	}}
	ctx := context.Background()
	if globalUDPPortMin == 0 || globalUDPPortMax == 0 {
		var err error
		for i := 0; i < 5; i++ {
			pc, e := lc.ListenPacket(ctx, "udp", "0.0.0.0:0")
			if e == nil {
				return pc, nil
			}
			err = e
			time.Sleep(time.Duration(i+1) * time.Millisecond)
		}
		return nil, fmt.Errorf("listen udp :0 failed after 5 attempts: %w", err)
	}
	start := globalUDPPortMin
	if lastUDPPort >= globalUDPPortMin && lastUDPPort < globalUDPPortMax {
		start = lastUDPPort + 1
	}
	for offset := 0; offset <= globalUDPPortMax-globalUDPPortMin; offset++ {
		port := start + offset
		if port > globalUDPPortMax {
			port = globalUDPPortMin + (port - globalUDPPortMax - 1)
		}
		pc, err := lc.ListenPacket(ctx, "udp", net.JoinHostPort("0.0.0.0", strconv.Itoa(port)))
		if err == nil {
			lastUDPPort = port
			return pc, nil
		}
	}
	return nil, fmt.Errorf("no available UDP port in range %d-%d", globalUDPPortMin, globalUDPPortMax)
}

// ListenPacketBound binds an ephemeral UDP socket pinned to the interface that
// carries traffic to dst, bypassing the TUN.
func ListenPacketBound(dst net.IP) (net.PacketConn, error) {
	lc := net.ListenConfig{}
	if bc := GetGlobalBindContext(); bc != nil {
		lc.Control = func(network, address string, c syscall.RawConn) error {
			return bc.BindSocket(c, dst)
		}
	}
	return lc.ListenPacket(context.Background(), "udp4", "0.0.0.0:0")
}

// Dialer establishes a connection to the destination through a proxy chain
type Dialer interface {
	Dial(dstAddr string, dstPort int) (net.Conn, error)
	ServerAddr() (string, int)
}

// ContextDialer is an optional extension implemented by dialers whose blocking
// steps (TCP connect, protocol handshake) can be interrupted by ctx.
// Callers must type-assert; a dialer that does not implement it falls back to
// Dial and therefore cannot be cancelled mid-handshake.
type ContextDialer interface {
	DialContext(ctx context.Context, dstAddr string, dstPort int) (net.Conn, error)
}

// DialTimeoutAware lets a dialer declare its worst-case handshake duration.
// Health checks use it as the per-proxy budget instead of a global timeout:
// a slow-but-healthy protocol (e.g. h_tunnel doing 3 serial HTTP HEADs)
// must not be judged dead just because it is slower than the default.
type DialTimeoutAware interface {
	MaxDialTimeout() time.Duration
}

// withCtxDeadline binds conn to ctx: it applies ctx's deadline to any blocking
// read/write (protocol handshake) and, on cancellation, forces the deadline
// into the past so a blocked Read returns immediately.
//
// The returned cleanup MUST be called once the handshake finishes: it stops
// watching ctx and clears the deadline so the connection behaves normally.
// It is a no-op when ctx is nil or has no deadline and is never cancelled.
func withCtxDeadline(ctx context.Context, conn net.Conn) (net.Conn, func()) {
	if ctx == nil || conn == nil {
		return conn, func() {}
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	return conn, func() {
		stop()
		_ = conn.SetDeadline(time.Time{})
	}
}

// dialWithContext prefers the dialer's cancellable path and falls back to Dial.
func dialWithContext(ctx context.Context, d Dialer, dstAddr string, dstPort int) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cd, ok := d.(ContextDialer); ok {
		return cd.DialContext(ctx, dstAddr, dstPort)
	}
	return d.Dial(dstAddr, dstPort)
}

// dialHandshakeConn dials the next hop with ctx propagation and returns a
// cleanup that clears the ctx-derived deadline once the protocol handshake on
// the returned conn has finished (success or failure). Callers must invoke it.
func dialHandshakeConn(ctx context.Context, owner *config.Proxy) (net.Conn, func(), error) {
	if owner == nil {
		return nil, func() {}, fmt.Errorf("dial handshake: nil proxy")
	}
	conn, err := dialProxyHop(ctx, owner, owner.Server, owner.Port)
	if err != nil {
		return nil, func() {}, err
	}
	conn, cleanup := withCtxDeadline(ctx, conn)
	return conn, cleanup, nil
}

// dialProxyHop dials owner's server through its via chain. When the next hop is
// direct, the hostname is resolved through the owning subscription's
// nameservers: public DNS may answer with a sinkholed address.
func dialProxyHop(ctx context.Context, owner *config.Proxy, addr string, port int) (net.Conn, error) {
	var via *config.Proxy
	var resolver config.ProxyResolver
	if owner != nil {
		via = owner.Next
		resolver = owner.ServerResolver
	}
	if (via == nil || strings.EqualFold(via.Type, config.ProxyDIRECT)) &&
		resolver != nil && net.ParseIP(addr) == nil {
		return dialProxyServerContext(ctx, resolver, addr, port)
	}
	return dialWithContext(ctx, NewDialer(via), addr, port)
}

// openConnCtx runs open and returns its result, abandoning (and closing) the
// pending connection when ctx is cancelled first. Used for dialers whose
// underlying API (SSH channel open, hysteria2 TCP) cannot take a context.
func openConnCtx(ctx context.Context, open func() (net.Conn, error)) (net.Conn, error) {
	if ctx == nil || ctx.Done() == nil {
		return open()
	}
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		c, err := open()
		ch <- result{conn: c, err: err}
	}()
	select {
	case r := <-ch:
		return r.conn, r.err
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.conn != nil {
				r.conn.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// UDPDialer establishes a UDP packet relay through a proxy.
// The returned net.PacketConn handles protocol-specific addressing internally;
// WriteTo sends data to the specified destination through the proxy, and
// ReadFrom returns data plus the source address as reported by the proxy.
type UDPDialer interface {
	DialPacket() (net.PacketConn, error)
}

// ControlDialer establishes a control connection to the registry.
// Each proxy type that supports BIND implements this: the connection targets
// the proxy's own server (which IS the registry), using protocol-specific
// handshake with PORT=1 to mark it as a control channel.
type ControlDialer interface {
	DialControl() (net.Conn, error)
}

// P2PDialer establishes a P2P frame transport to a peer.
// Each proxy type that supports BIND implements this: the connection targets
// the proxy's own server using protocol-specific handshake with PORT=2.
type P2PDialer interface {
	DialP2P() (frame.FrameTransport, error)
}

// P2PMeshLegDialer opens the X-L MESH data leg addressed to a peer link Seq.
// It is optional: only protocol dialers whose P2P base can serve the request
// set (h_tunnel over BIND) implement it. There is no HEAD or channel
// allocation — the returned transport POSTs/GETs frames directly with X-L.
//
// nextWriteSeq is owned by the caller and must be link-scoped: the passive
// carrier's X-S reorder buffer outlives one request set, so a reconnect must
// keep numbering upward rather than restarting at 1. generation identifies the
// request set so the passive side can reset that buffer on reopen.
type P2PMeshLegDialer interface {
	DialP2PMeshLeg(seq uint16, generation uint64, nextWriteSeq func() uint64) (frame.FrameTransport, error)
}

// ReverseDialer establishes a reverse data connection.
// The connection targets the proxy's own server using BIND PORT=0,
// matching with a client's BIND on the proxy server.
// dstAddr is the reverse address (e.g. dynamic address) sent in the BIND
// request — the server validates it against known reverse/dynamic addresses.
type ReverseDialer interface {
	DialReverse(dstAddr string) (net.Conn, error)
}

// BaseDialer holds fields and logic common to all proxy dialers.
type BaseDialer struct {
	Proxy     *config.Proxy
	ConnID    string // correlates inbound and outbound logs for the same connection
	dialDepth int    // current chain depth for recursion guard
}

func (d *BaseDialer) SetConnID(id string) { d.ConnID = id }
func (d *BaseDialer) setDepth(depth int)  { d.dialDepth = depth }

// ServerAddr returns the effective host:port for connecting to this proxy server.
// Used for health checks and control connections. Subtypes may override to
// extract address from protocol-specific fields (e.g. h_tunnel URL).
func (d *BaseDialer) ServerAddr() (string, int) {
	return d.Proxy.Server, d.Proxy.Port
}

// ConnIDStr returns the connection ID for logging, or "N/A" if unset.
func (d *BaseDialer) ConnIDStr() string {
	if d.ConnID != "" {
		return d.ConnID
	}
	return "N/A"
}

type connIDSetter interface {
	SetConnID(string)
}

// TryReverse obtains a connection from the reverse registry if ReverseAddress is configured.
// The returned conn is already wrapped in ReverseFramedConn with a mode-indicator
// DATA frame sent, so callers can write application-layer bytes directly.
func (d *BaseDialer) TryReverse() (net.Conn, error) {
	if d.Proxy == nil || d.Proxy.ReverseAddress == "" {
		return nil, nil
	}
	registry := reverse.GlobalRegistry()
	if registry == nil {
		return nil, fmt.Errorf("reverse registry not initialized")
	}
	conn, err := registry.Match(d.Proxy.ReverseAddress)
	if err != nil {
		return nil, err
	}
	framedConn := frame.NewReverseFramedConn(conn)
	// Send empty DATA frame as mode indicator so the server-side handler
	// in StartReverseMapping can distinguish TCP vs UDP_CHANNEL mode.
	if _, werr := framedConn.Write(nil); werr != nil {
		framedConn.Close()
		return nil, fmt.Errorf("reverse: mode frame fail: %w", werr)
	}
	return framedConn, nil
}

// stubDialer returns an error for unsupported proxy types
type stubDialer struct {
	name string
}

func (s *stubDialer) Dial(dstAddr string, dstPort int) (net.Conn, error) {
	return nil, fmt.Errorf("proxy type '%s' is not yet implemented", s.name)
}

func (s *stubDialer) ServerAddr() (string, int) {
	return "", 0
}

// NewDialer creates a Dialer from a Proxy config (follows the proxy chain).
//
// When proxy.IsP2P() is true (socks5/trojan/h_tunnel with p2p enabled), the
// returned Dialer's Dial() bypasses protocol handshake and routes directly
// through the mesh IPIP tunnel (see docs/plans/dialer_bind_strategy.md §"v1/v2
// dispatch for Dial() 路径"). Other proxy types have IsP2P()==false and
// retain their v1 protocol handshake path unchanged.
func NewDialer(proxy *config.Proxy) Dialer {
	if proxy == nil {
		return &DirectDialer{}
	}
	var d Dialer
	switch strings.ToUpper(proxy.Type) {
	case config.ProxyDIRECT:
		return &DirectDialer{}
	case config.ProxySOCKS5:
		d = &Socks5Dialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case config.ProxyTROJAN:
		d = &TrojanDialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case config.ProxyH_TUNNEL:
		d = &HTunnelDialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case config.ProxyHYSTERIA2:
		d = &Hysteria2Dialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case config.ProxyVLESS:
		d = &VLESSDialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case config.ProxyANYTLS:
		d = &AnyTLSDialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case config.ProxySSH:
		d = &SSHDialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case "SS":
		d = &ShadowsocksDialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case config.ProxyHTTP:
		d = &HTTPDialer{BaseDialer: BaseDialer{Proxy: proxy}}
	default:
		return &stubDialer{name: proxy.Type}
	}

	// v2 dispatch: must have both p2p=true AND v2=true to use mesh direct path.
	// v2=false (default) keeps the v1 protocol-handshake path (stable baseline).
	if proxy.IsP2P() && proxy.V2 {
		return &meshAwareDialer{proxy: proxy, underlying: d}
	}
	return d
}

// meshAwareDialer replaces a protocol-handshake Dialer when proxy.IsP2P() is
// true. The data path does NOT traverse the proxy server (SOCKS5/Trojan/h_tunnel);
// instead, the local gVisor netstack handles the TCP connect and routes the IP
// packet through the mesh IPIP tunnel to the remote peer's netstack, which
// performs the actual outbound via its own physical interface.
//
// Dial() uses the v2 mesh path. Protocol-specific methods (DialControl/DialP2P/
// DialReverse/DialPacket) delegate to the underlying v1 dialer, because P2P
// session setup, control channels, reverse connections and UDP still use the
// proxy protocol handshake even in v2 mode.
type meshAwareDialer struct {
	proxy      *config.Proxy
	underlying Dialer
}

// v2 fallback observability. The mesh side can be unavailable for normal
// reasons (peer restart, carrier redial, session just ended, startup order).
// Falling back to the same proxy's v1 protocol path is safe and keeps the
// egress node unchanged; see docs/plans/htunnel-p2p-control-data-planes.md §4.1.
var (
	v2FallbackCount    atomic.Uint64
	v2FallbackLogMu    sync.Mutex
	v2FallbackLogAt    = make(map[string]time.Time)
	v2FallbackLogEvery = 30 * time.Second
)

// V2FallbackCount reports how many dials used the v1 path because the v2 mesh
// side was not ready. Intended for diagnostics and future observability wiring.
func V2FallbackCount() uint64 { return v2FallbackCount.Load() }

func (d *meshAwareDialer) fallbackV1(dstAddr string, dstPort int, reason string) (net.Conn, error) {
	v2FallbackCount.Add(1)
	name := ""
	if d.proxy != nil {
		name = d.proxy.Name
	}
	now := time.Now()
	v2FallbackLogMu.Lock()
	if now.Sub(v2FallbackLogAt[name]) >= v2FallbackLogEvery {
		v2FallbackLogAt[name] = now
		util.LogModuleWarn("dialer", "[V2-DIAL-FALLBACK] proxy=%s dst=%s:%d reason=%s; using v1 path", name, dstAddr, dstPort, reason)
	}
	v2FallbackLogMu.Unlock()
	conn, err := d.underlying.Dial(dstAddr, dstPort)
	if err != nil {
		return nil, fmt.Errorf("v1 fallback after v2 %s: %w", reason, err)
	}
	return conn, nil
}

func (d *meshAwareDialer) Dial(dstAddr string, dstPort int) (net.Conn, error) {
	// v2 data path: domain vs IP handling differs
	// - Domain: resolve locally, then dial via peer's network (no IPIP)
	// - Bare IP: dial directly with IPIP + routeFunc
	util.LogModuleDebug("dialer", "[V2-DISPATCH] meshAwareDialer.Dial dst=%s:%d proxy=%s", dstAddr, dstPort, d.proxy.Name)

	if GlobalNetstackDialV2Func == nil {
		return d.fallbackV1(dstAddr, dstPort, "netstack-v2-not-initialized")
	}

	// Check if peer's LinkNIC is ready before attempting v2 path
	if mesh.V2RouteLookup == nil {
		return d.fallbackV1(dstAddr, dstPort, "route-lookup-not-initialized")
	}

	linkNICID, peerSubnet, _, ok := mesh.V2RouteLookup(d.proxy.Name)
	if !ok || peerSubnet == nil || linkNICID == 0 {
		return d.fallbackV1(dstAddr, dstPort, "peer-link-not-ready")
	}

	if ip := net.ParseIP(dstAddr); ip == nil {
		// Domain: resolve via peer's DNS server, then dial directly (no IPIP)
		// 1. Calculate peer's DNS server IP (subnet+3 = GIP)
		dnsIP := mesh.CalculateDNSIP(peerSubnet)
		if dnsIP == nil {
			return nil, fmt.Errorf("v2 dial: cannot calculate DNS IP for subnet %s", peerSubnet)
		}
		util.LogModuleDebug("dialer", "[V2-DISPATCH] resolving %s via peer DNS %s", dstAddr, dnsIP)
		// 2. Resolve domain via peer's DNS server
		if GlobalRemoteDNSResolverFunc == nil {
			return d.fallbackV1(dstAddr, dstPort, "remote-dns-not-initialized")
		}
		ips, err := GlobalRemoteDNSResolverFunc(dstAddr, dnsIP)
		if err != nil || len(ips) == 0 {
			return nil, fmt.Errorf("v2 dial: resolve %s via %s: %w", dstAddr, dnsIP, err)
		}
		// Prefer IPv4
		resolvedIP := ips[0]
		for _, ip := range ips {
			if ip4 := ip.To4(); ip4 != nil {
				resolvedIP = ip4
				break
			}
		}
		util.LogModuleDebug("dialer", "[V2-DISPATCH] resolved %s -> %s via peer DNS, dialing directly (no IPIP)", dstAddr, resolvedIP)
		// 3. Dial directly (no IPIP, no routeFunc) - goes through peer's local network
		targetAddr := net.JoinHostPort(resolvedIP.String(), strconv.Itoa(dstPort))
		return GlobalNetstackDialV2Func("tcp", targetAddr, nil)
	} else {
		// Bare IP: IPIP encapsulation + routeFunc
		util.LogModuleDebug("dialer", "[V2-DISPATCH] dialing bare IP %s:%d via proxy %s with IPIP encapsulation", dstAddr, dstPort, d.proxy.Name)
		targetAddr := net.JoinHostPort(dstAddr, strconv.Itoa(dstPort))
		routeFunc := mesh.CreateV2RouteFunc(d.proxy.Name)
		return GlobalNetstackDialV2Func("tcp", targetAddr, routeFunc)
	}
}

// ServerAddr returns empty for mesh dialer: no proxy server is in the data path.
func (d *meshAwareDialer) ServerAddr() (string, int) { return "", 0 }

// DialP2P delegates to the underlying v1 dialer. P2P session setup still uses
// the proxy protocol handshake (PORT=2) even in v2 mode.
func (d *meshAwareDialer) DialP2P() (frame.FrameTransport, error) {
	if p, ok := d.underlying.(P2PDialer); ok {
		return p.DialP2P()
	}
	return nil, fmt.Errorf("proxy type '%s' does not support P2P", d.proxy.Type)
}

// DialP2PMeshLeg delegates to the underlying v1 dialer. Only h_tunnel over a
// BIND base implements it; other proxies report "does not support".
func (d *meshAwareDialer) DialP2PMeshLeg(seq uint16, generation uint64, nextWriteSeq func() uint64) (frame.FrameTransport, error) {
	if m, ok := d.underlying.(P2PMeshLegDialer); ok {
		return m.DialP2PMeshLeg(seq, generation, nextWriteSeq)
	}
	return nil, fmt.Errorf("proxy type '%s' does not support the MESH data leg", d.proxy.Type)
}

// DialControl delegates to the underlying v1 dialer. Control connections use
// the proxy protocol handshake (PORT=1).
func (d *meshAwareDialer) DialControl() (net.Conn, error) {
	if c, ok := d.underlying.(ControlDialer); ok {
		return c.DialControl()
	}
	return nil, fmt.Errorf("proxy type '%s' does not support control dial", d.proxy.Type)
}

// DialReverse delegates to the underlying v1 dialer. Reverse connections use
// the proxy protocol BIND (PORT=0).
func (d *meshAwareDialer) DialReverse(dstAddr string) (net.Conn, error) {
	if r, ok := d.underlying.(ReverseDialer); ok {
		return r.DialReverse(dstAddr)
	}
	return nil, fmt.Errorf("proxy type '%s' does not support reverse dial", d.proxy.Type)
}

// DialPacket delegates to the underlying v1 dialer. UDP forwarding still uses
// the proxy protocol's UDP ASSOCIATE.
func (d *meshAwareDialer) DialPacket() (net.PacketConn, error) {
	if u, ok := d.underlying.(UDPDialer); ok {
		return u.DialPacket()
	}
	return nil, fmt.Errorf("proxy type '%s' does not support UDP forwarding", d.proxy.Type)
}

const maxDialDepth = 10

// ChainDial dials through a proxy chain: first dials the bottom-most proxy,
// then each layer establishes its protocol on top
func ChainDial(proxy *config.Proxy, dstAddr string, dstPort int) (net.Conn, error) {
	return chainDial(proxy, dstAddr, dstPort, "", 0)
}

// ChainDialWithID is like ChainDial but attaches a connection ID so that
// outbound dial logs can be correlated with the inbound accept logs.
func ChainDialWithID(proxy *config.Proxy, dstAddr string, dstPort int, connID string) (net.Conn, error) {
	return chainDial(proxy, dstAddr, dstPort, connID, 0)
}

// DialToProxy dials through the proxy's via-chain to reach the proxy's own server.
// Used for TCP connectivity health checks.
func DialToProxy(p *config.Proxy) (net.Conn, error) {
	return DialToProxyContext(context.Background(), p)
}

// DialToProxyContext is DialToProxy with cancellation support.
func DialToProxyContext(ctx context.Context, p *config.Proxy) (net.Conn, error) {
	if p == nil {
		return nil, fmt.Errorf("nil proxy")
	}
	d := NewDialer(p)
	if ma, ok := d.(*meshAwareDialer); ok {
		// v2 数据路径不经代理服务器（meshAwareDialer.ServerAddr 为空），
		// 健康检查退回底层 v1 协议拨号，探测服务器可达性。
		d = ma.underlying
	}
	server, port := d.ServerAddr()
	util.LogModuleDebug("dialer", "%s: ServerAddr() = %s:%d", p.Name, server, port)
	if p.Next != nil && !strings.EqualFold(p.Next.Type, config.ProxyDIRECT) {
		util.LogModuleDebug("dialer", "%s: dialing via %s (%s:%d)", p.Name, p.Next.Name, server, port)
		nextDialer := NewDialer(p.Next)
		conn, err := dialWithContext(ctx, nextDialer, server, port)
		if err != nil {
			util.LogModuleDebug("dialer", "%s: via dial failed: %v", p.Name, err)
			return nil, err
		}
		util.LogModuleDebug("dialer", "%s: via dial success", p.Name)
		return conn, nil
	}
	util.LogModuleDebug("dialer", "%s: direct dial to %s:%d", p.Name, server, port)
	conn, err := dialProxyServerContext(ctx, p.ServerResolver, server, port)
	if err != nil {
		util.LogModuleDebug("dialer", "%s: direct dial failed: %v", p.Name, err)
		return nil, err
	}
	util.LogModuleDebug("dialer", "%s: direct dial success", p.Name)
	return conn, nil
}

// PreWarmSSHProxies establishes SSH connections eagerly for all SSH-type proxies
// in the list so that the first user request does not pay the handshake latency.
func PreWarmSSHProxies(proxies []*config.Proxy) {
	for _, p := range proxies {
		if p == nil || !p.IsEnabled() {
			continue
		}
		if strings.EqualFold(p.Type, config.ProxySSH) {
			d := &SSHDialer{BaseDialer: BaseDialer{Proxy: p}}
			if err := d.PreWarm(); err != nil {
				util.LogModuleWarn("dialer", "pre-warm failed: %v", p.Name, err)
			}
		}
	}
}

func chainDial(proxy *config.Proxy, dstAddr string, dstPort int, connID string, depth int) (net.Conn, error) {
	return chainDialContext(context.Background(), proxy, dstAddr, dstPort, connID, depth)
}

// ChainDialContext is ChainDial with cancellation support.
func ChainDialContext(ctx context.Context, proxy *config.Proxy, dstAddr string, dstPort int) (net.Conn, error) {
	return chainDialContext(ctx, proxy, dstAddr, dstPort, "", 0)
}

func chainDialContext(ctx context.Context, proxy *config.Proxy, dstAddr string, dstPort int, connID string, depth int) (net.Conn, error) {
	if depth > maxDialDepth {
		return nil, fmt.Errorf("dial: max chain depth exceeded (%d), possible recursive proxy rule for %s:%d", maxDialDepth, dstAddr, dstPort)
	}

	d := NewDialer(proxy)
	if s, ok := d.(connIDSetter); ok && connID != "" {
		s.SetConnID(connID)
	}
	if dd, ok := d.(interface{ setDepth(int) }); ok {
		dd.setDepth(depth)
	}
	return dialWithContext(ctx, d, dstAddr, dstPort)
}

// stubUDPDialer returns an error for unsupported proxy types
type stubUDPDialer struct {
	name string
}

func (s *stubUDPDialer) DialPacket() (net.PacketConn, error) {
	return nil, fmt.Errorf("proxy type '%s' does not support UDP forwarding", s.name)
}

// NewUDPDialer creates a UDPDialer from a Proxy config.
func NewUDPDialer(proxy *config.Proxy) UDPDialer {
	if proxy == nil {
		return &DirectDialer{}
	}
	if proxy.ReverseAddress != "" {
		return &reverseRegistryDialer{BaseDialer: BaseDialer{Proxy: proxy}}
	}
	switch strings.ToUpper(proxy.Type) {
	case config.ProxyDIRECT:
		return &DirectDialer{}
	case config.ProxySOCKS5:
		return &Socks5Dialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case "SS":
		return &ShadowsocksDialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case config.ProxyVLESS:
		return &VLESSDialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case config.ProxyH_TUNNEL:
		return &HTunnelDialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case config.ProxyTROJAN:
		return &TrojanDialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case config.ProxyHYSTERIA2:
		return &Hysteria2Dialer{BaseDialer: BaseDialer{Proxy: proxy}}
	case config.ProxyANYTLS:
		return &AnyTLSDialer{BaseDialer: BaseDialer{Proxy: proxy}}
	default:
		return &stubUDPDialer{name: proxy.Type}
	}
}

// ChainUDPDial creates a UDP tunnel through a proxy chain.
// For DIRECT or nil, uses a route-aware local UDP socket.
// For SOCKS5/Trojan/etc., creates their respective UDP ASSOCIATE,
// which tunnels TCP control through the next hop in the chain.
func ChainUDPDial(proxy *config.Proxy) (net.PacketConn, error) {
	if proxy == nil || strings.ToUpper(proxy.Type) == config.ProxyDIRECT {
		return (&DirectDialer{}).DialPacket()
	}
	d := NewUDPDialer(proxy)
	return d.DialPacket()
}
