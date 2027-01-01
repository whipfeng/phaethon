package dialer

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"phaethon/config"
	"phaethon/util"
)

// BindContext holds the network context captured at TUN startup. It is used by
// DialRouteAware / ListenPacketRouteAware to bind outbound sockets to the
// correct physical interface, preventing traffic from looping back into the TUN
// device.
type BindContext struct {
	DefaultIfaceName   string
	DefaultIfaceIndex  int
	TUNLUID            uint64 // Windows only
	TUNIfaceName       string // Linux/Darwin: used to exclude TUN from route lookups
	DefaultGateway     net.IP
	OriginalDNSServers []string // upstream DNS before TUN redirect
}

var globalBindContext atomic.Pointer[BindContext]

// GlobalDNSResolverFunc resolves a domain name through the DNS hijacker, returning a fakeIP.
// Used by MeshDial for domain resolution before netstack dialing.
var GlobalDNSResolverFunc func(domain string) (net.IP, error)

// GlobalRemoteDNSResolverFunc resolves a domain name through a remote DNS server.
// Used by v2 mesh dialer to resolve domains via peer's DNS server.
// Parameters: domain, dnsServerIP
// Returns: resolved IP addresses
var GlobalRemoteDNSResolverFunc func(domain string, dnsServer net.IP) ([]net.IP, error)

// GlobalModeBTable tracks Mode B (proxy entry) connections for source address resolution.
// Set by main_engine.go when mesh is initialized.
var GlobalModeBTable interface {
	Register(proto byte, dstAddr string, srcPort uint16, clientAddr string, inbound string, mapping *config.Mapping)
	Unregister(proto byte, dstAddr string, srcPort uint16)
}

// GlobalNetstackDialWithModeBFunc is the custom dial function that registers in ModeBTable
// before sending SYN. Set by main_engine.go.
var GlobalNetstackDialWithModeBFunc func(network, addr string, clientAddr string, inbound string, mapping *config.Mapping) (net.Conn, error)

// GlobalNetstackDialWithModeBContextFunc is the context-aware variant used by
// MeshDial so an unreachable mesh destination cannot block a forwarder
// connection indefinitely. Set by main_engine.go.
var GlobalNetstackDialWithModeBContextFunc func(ctx context.Context, network, addr string, clientAddr string, inbound string, mapping *config.Mapping) (net.Conn, error)

// GlobalNetstackDialV2Func dials a TCP connection with a per-endpoint RouteFunc
// for v2 proxy connections. Set by main_engine.go. The routeFunc parameter is
// called by the gVisor fork's TCP connect path to determine IPIP routing.
var GlobalNetstackDialV2Func func(network, addr string, routeFunc func() stack.RouteDecision) (net.Conn, error)

// GlobalMeshEgressFunc resolves the mesh egress node ID for (src, dst) by
// re-running the RouteSelector decision (display-only "via" label for connlog).
// src is the real client source; nil when unknown. Set by main_engine.go; nil
// on non-mesh nodes.
var GlobalMeshEgressFunc func(srcIP, dstIP net.IP) string

// UnregisterModeB is a helper to unregister a Mode B connection by destination and source port.
func UnregisterModeB(proto byte, dstAddr string, dstPort int, srcPort uint16) {
	if GlobalModeBTable == nil {
		return
	}
	dstKey := net.JoinHostPort(dstAddr, strconv.Itoa(dstPort))
	GlobalModeBTable.Unregister(proto, dstKey, srcPort)
}

// meshDialTimeout bounds a forwarder's outbound MeshDial. Unreachable mesh
// destinations are rejected immediately by the RouteSelector Drop decision;
// this timeout covers the remaining connect hangs.
const meshDialTimeout = 15 * time.Second

// MeshDial dials destination through mesh network.
// Registers in ModeBTable before sending SYN, ensuring the forwarder can find
// the entry for local loopback cases.
//
// The returned fwdKey is the inner 5-tuple "local>remote" as seen inside the
// mesh (VIP source, fakeIP destination). Every mesh hop observes the same
// inner tuple, making fwdKey the stable cross-node correlation key (connlog
// FwdKey); it is empty when the dial fails.
func MeshDial(dstAddr string, dstPort int, clientAddr string, inbound string, mapping *config.Mapping) (net.Conn, string, error) {
	dialStart := time.Now()
	util.LogModuleDebug("bind", "starting: dst=%s:%d client=%s inbound=%s", dstAddr, dstPort, clientAddr, inbound)

	if GlobalNetstackDialWithModeBFunc == nil {
		return nil, "", fmt.Errorf("mesh not initialized")
	}

	var targetAddr string
	if ip := net.ParseIP(dstAddr); ip == nil {
		// Domain: resolve through netstack DNS to get Fake-IP
		if GlobalDNSResolverFunc == nil {
			return nil, "", fmt.Errorf("mesh dial: DNS resolver not available for domain: %s", dstAddr)
		}
		dnsStart := time.Now()
		fakeIP, err := GlobalDNSResolverFunc(dstAddr)
		dnsDuration := time.Since(dnsStart)
		if err != nil {
			util.LogModuleWarn("bind", "DNS resolve failed for %s after %v: %v", dstAddr, dnsDuration, err)
			return nil, "", fmt.Errorf("mesh dial: resolve %s: %w", dstAddr, err)
		}
		util.LogModuleInfo("bind", "DNS resolved %s -> %s (FakeIP) in %v", dstAddr, fakeIP, dnsDuration)
		targetAddr = net.JoinHostPort(fakeIP.String(), strconv.Itoa(dstPort))
	} else {
		targetAddr = net.JoinHostPort(dstAddr, strconv.Itoa(dstPort))
	}

	util.LogModuleInfo("bind", "netstack dialing %s (original dst=%s:%d, domain=%s)", targetAddr, dstAddr, dstPort, dstAddr)
	netstackDialStart := time.Now()
	var conn net.Conn
	var err error
	if GlobalNetstackDialWithModeBContextFunc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), meshDialTimeout)
		conn, err = GlobalNetstackDialWithModeBContextFunc(ctx, "tcp", targetAddr, clientAddr, inbound, mapping)
		cancel()
	} else {
		conn, err = GlobalNetstackDialWithModeBFunc("tcp", targetAddr, clientAddr, inbound, mapping)
	}
	netstackDialDuration := time.Since(netstackDialStart)
	if err != nil {
		util.LogModuleWarn("bind", "netstack dial failed for %s after %v: %v", targetAddr, netstackDialDuration, err)
		return nil, "", err
	}
	util.LogModuleDebug("bind", "netstack dial completed in %v, local=%s remote=%s",
		netstackDialDuration, conn.LocalAddr(), conn.RemoteAddr())

	// Inner 5-tuple as seen across the mesh: VIP source (post-SNAT) and the
	// fakeIP target. Identical on every hop — this is the correlation key.
	fwdKey := conn.LocalAddr().String() + ">" + conn.RemoteAddr().String()

	util.SetTCPNoDelay(conn)
	totalDuration := time.Since(dialStart)
	util.LogModuleDebug("bind", "completed: dst=%s total=%v", targetAddr, totalDuration)
	return conn, fwdKey, nil
}

// SetGlobalBindContext injects the context captured by the TUN engine. Passing
// nil clears the context and restores standard dial behavior.
func SetGlobalBindContext(bc *BindContext) {
	globalBindContext.Store(bc)
}

// GetGlobalBindContext returns the currently active BindContext, or nil if TUN
// is not enabled.
func GetGlobalBindContext() *BindContext {
	return globalBindContext.Load()
}

// BindSocket binds the raw socket to the interface that should carry traffic to
// dst. When dst is nil, it binds to the default physical interface. The actual
// platform logic lives in bind_*.go.
func (b *BindContext) BindSocket(c syscall.RawConn, dst net.IP) error {
	if b == nil {
		return nil
	}
	return b.bindSocket(c, dst)
}

// DialRouteAware dials addr using a socket bound to the correct physical
// interface. If no BindContext is active, it falls back to net.DialTimeout.
func DialRouteAware(network, addr string) (net.Conn, error) {
	return DialRouteAwareContext(context.Background(), network, addr)
}

// DialRouteAwareContext is DialRouteAware with cancellation support.
// Cancellation covers both the DNS lookup and the TCP connect.
func DialRouteAwareContext(ctx context.Context, network, addr string) (net.Conn, error) {
	bc := GetGlobalBindContext()
	if bc == nil {
		d := net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		return d.DialContext(ctx, network, addr)
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("route-aware: parse addr: %w", err)
	}

	// Already an IP: bind directly to the route-table chosen interface.
	if ip := net.ParseIP(host); ip != nil {
		return dialBoundContext(ctx, network, addr, ip)
	}

	// Domain name: resolve through the upstream DNS (bypassing TUN DNS
	// hijacker) and then try each resolved IP.
	ips, err := ResolveRouteAware(host)
	if err != nil {
		return nil, fmt.Errorf("route-aware: resolve %s: %w", host, err)
	}

	var firstErr error
	for _, ipStr := range ips {
		ip := net.ParseIP(ipStr)
		if ip == nil {
			continue
		}
		conn, err := dialBoundContext(ctx, network, net.JoinHostPort(ip.String(), port), ip)
		if err == nil {
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("no usable IP for %s", host)
	}
	return nil, firstErr
}

// ResolveRouteAware resolves host using the original upstream DNS servers with
// sockets bound to the interface determined by routing (excluding TUN interface).
// If no BindContext is active, it falls back to net.LookupHost.
func ResolveRouteAware(host string) ([]string, error) {
	bc := GetGlobalBindContext()
	if bc == nil {
		return net.LookupHost(host)
	}

	servers := bc.OriginalDNSServers
	if len(servers) == 0 {
		// No captured servers; fall back to standard resolution. This may be
		// hijacked by TUN DNS, but it is the best we can do.
		return net.LookupHost(host)
	}

	serverIP := net.ParseIP(servers[0])
	serverAddr := net.JoinHostPort(servers[0], "53")

	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := net.Dialer{Timeout: 3 * time.Second}
			if bc != nil {
				d.Control = func(network, address string, c syscall.RawConn) error {
					return bc.BindSocket(c, serverIP)
				}
			}
			return d.DialContext(ctx, network, serverAddr)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return r.LookupHost(ctx, host)
}

// dialBound dials addr with a socket bound to the interface chosen for dst.
func dialBound(network, addr string, dst net.IP) (net.Conn, error) {
	return dialBoundContext(context.Background(), network, addr, dst)
}

// dialBoundContext is dialBound with cancellation support.
func dialBoundContext(ctx context.Context, network, addr string, dst net.IP) (net.Conn, error) {
	bc := GetGlobalBindContext()
	d := net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	if bc != nil {
		if ifaceName := resolveIfaceForDst(bc, dst); ifaceName != "" {
			if iface, err := net.InterfaceByName(ifaceName); err == nil {
				if localIP := selectLocalIP(iface.Index, dst); localIP != nil {
					d.LocalAddr = &net.TCPAddr{IP: localIP}
				}
			}
		}
		d.Control = func(network, address string, c syscall.RawConn) error {
			return bc.BindSocket(c, dst)
		}
	}

	return d.DialContext(ctx, network, addr)
}

// resolveIfaceForDst returns the interface name that should be used for traffic
// to dst, simulating the kernel's routing decision while excluding TUN routes.
func resolveIfaceForDst(bc *BindContext, dst net.IP) string {
	return bc.ResolveIface(dst)
}

// GetLocalIPForDial returns the local IP that DialRouteAware would bind to for traffic to dst.
// Used for local mesh connections where we need to dial the same IP we'd bind to.
func GetLocalIPForDial(dst net.IP) net.IP {
	bc := GetGlobalBindContext()
	if bc == nil {
		// No bind context, use loopback
		return net.ParseIP("127.0.0.1")
	}

	ifaceName := resolveIfaceForDst(bc, dst)
	if ifaceName == "" {
		return net.ParseIP("127.0.0.1")
	}

	iface, err := net.InterfaceByName(ifaceName)
	if err != nil {
		return net.ParseIP("127.0.0.1")
	}

	localIP := selectLocalIP(iface.Index, dst)
	if localIP == nil {
		return net.ParseIP("127.0.0.1")
	}
	return localIP
}

// ResolveIface returns the interface name for traffic to dst by doing a
// route lookup that excludes the TUN interface. Results are cached for 30s.
func (b *BindContext) ResolveIface(dst net.IP) string {
	if dst == nil {
		return b.DefaultIfaceName
	}
	if cached, ok := cachedRoute(dst, "resolve"); ok {
		return cached
	}
	iface := routeIfaceForDst(b, dst)
	if iface != "" {
		setCachedRoute(dst, "resolve", iface)
	}
	return iface
}

// ListenPacketRouteAware creates a UDP socket bound to the default physical
// interface. If no BindContext is active, it falls back to ListenUDPWithAddr
// (respecting the global UDP port range).
func ListenPacketRouteAware(network, laddr string) (net.PacketConn, error) {
	bc := GetGlobalBindContext()
	if bc == nil {
		return ListenUDPWithAddr(laddr)
	}
	return listenPacketBound(network, laddr, nil, bc)
}

// ListenPacketBoundTo creates a UDP socket bound to the interface chosen for
// dst. If dst is nil, it binds to the default physical interface.
func ListenPacketBoundTo(network, laddr string, dst net.IP) (net.PacketConn, error) {
	bc := GetGlobalBindContext()
	if bc == nil {
		return ListenUDPWithAddr(laddr)
	}
	return listenPacketBound(network, laddr, dst, bc)
}

// listenPacketBound creates a PacketConn with an optional route-aware bind.
func listenPacketBound(network, laddr string, dst net.IP, bc *BindContext) (net.PacketConn, error) {
	if network == "" {
		network = "udp"
	}
	// Go's "udp" listener binds an IPv6 dual-stack wildcard socket on Windows.
	// IP_UNICAST_IF (IPv4) is ineffective on an AF_INET6 socket, so outbound
	// IPv4 datagrams fall back to the OS route table (0.0.0.0/1 -> TUN) and
	// loop back into the forwarder. Force an IPv4 socket for IPv4/no-dst binds.
	if network == "udp" && (dst == nil || dst.To4() != nil) {
		if laddr == "" || laddr == ":0" {
			network = "udp4"
			laddr = "0.0.0.0:0"
		}
	}
	util.LogModuleDebug("bind", "listenPacketBound network=%s laddr=%s dst=%v", network, laddr, dst)

	lc := net.ListenConfig{}

	if bc != nil {
		lc.Control = func(network, address string, c syscall.RawConn) error {
			return bc.BindSocket(c, dst)
		}
	}

	// Respect the global UDP port range if configured.
	if globalUDPPortMin > 0 && globalUDPPortMax >= globalUDPPortMin {
		return listenPacketWithPortRange(lc, network, laddr, dst, bc)
	}

	addr := laddr
	if addr == "" {
		addr = ":0"
	}
	return lc.ListenPacket(context.Background(), network, addr)
}

// listenPacketWithPortRange mirrors ListenUDPWithAddr logic but with a custom
// ListenConfig for route-aware binding.
func listenPacketWithPortRange(lc net.ListenConfig, network, laddr string, dst net.IP, bc *BindContext) (net.PacketConn, error) {
	ip := net.ParseIP(laddr)
	if ip == nil {
		ip = net.IPv4zero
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
		addr := &net.UDPAddr{IP: ip, Port: port}
		conn, err := lc.ListenPacket(context.Background(), network, addr.String())
		if err == nil {
			lastUDPPort = port
			return conn, nil
		}
	}
	return nil, fmt.Errorf("no available UDP port in range %d-%d", globalUDPPortMin, globalUDPPortMax)
}

// routeCache caches (destination IP, network) -> chosen interface index/name.
// The value is a string; on Windows/Darwin it stores the interface index, on
// Linux the interface name.
type routeCacheEntry struct {
	value   string
	expires time.Time
}

var (
	routeCacheMu sync.RWMutex
	routeCache   = make(map[string]routeCacheEntry)
)

func routeCacheKey(dst net.IP, network string) string {
	return dst.String() + "#" + network
}

func cachedRoute(dst net.IP, network string) (string, bool) {
	if dst == nil {
		return "", false
	}
	routeCacheMu.RLock()
	defer routeCacheMu.RUnlock()
	ent, ok := routeCache[routeCacheKey(dst, network)]
	if !ok || time.Now().After(ent.expires) {
		return "", false
	}
	return ent.value, true
}

func setCachedRoute(dst net.IP, network string, value string) {
	if dst == nil {
		return
	}
	routeCacheMu.Lock()
	defer routeCacheMu.Unlock()
	routeCache[routeCacheKey(dst, network)] = routeCacheEntry{value: value, expires: time.Now().Add(30 * time.Second)}
}

func currentDefaultIndex(bc *BindContext) int {
	idx := bc.DefaultIfaceIndex
	if bc.DefaultIfaceName != "" {
		if iface, err := net.InterfaceByName(bc.DefaultIfaceName); err == nil {
			idx = iface.Index
		}
	}
	return idx
}

// indexFromCache parses a cached route value as an interface index.
func indexFromCache(s string) int {
	idx, _ := strconv.Atoi(s)
	return idx
}
