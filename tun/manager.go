package tun

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"phaethon/config"
	"phaethon/connlog"
	"phaethon/db"
	"phaethon/dialer"
	"phaethon/mesh"
	"phaethon/util"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// pktBufPool recycles inbound packet buffers (audit item 12). After
// injectPacket returns, gVisor has copied the data (MakeWithData), so the
// buffer can be safely reused.
var pktBufPool = sync.Pool{New: func() interface{} { return make([]byte, 2048) }}

// getPooledPktBuf returns a buffer with length n, reusing the pool when the
// capacity suffices.
func getPooledPktBuf(n int) []byte {
	b := pktBufPool.Get().([]byte)
	if cap(b) < n {
		pktBufPool.Put(b)
		return make([]byte, n)
	}
	return b[:n]
}

// Manager manages the TUN device I/O and lifecycle.
// tunState is the lifecycle state of the TUN device (D8). All transitions are
// serialized by lifecycleMu so admin toggles cannot race Start/Stop.
type tunLifecycleState int32

const (
	tunIdle tunLifecycleState = iota
	tunStarting
	tunRunningState
	tunStopping
)

type Manager struct {
	// lifecycleMu serializes start/stop/toggle; it is taken before e.mu.
	lifecycleMu sync.Mutex
	state       tunLifecycleState
	// dnsIface records the interface the system DNS was registered on at
	// startup, so StopTUN restores exactly the same one.
	dnsIface string

	tunConfig  *config.TUNConfig
	proxies    []*config.Proxy
	device     Device
	netstack   *mesh.Netstack
	routeMgr   *RouteManager
	dhcpSrv    DHCPServer
	prefixLen  int
	meshHostIP net.IP // expected TUN interface address (subnet+2), used for residual cleanup matching
	dataDir    string

	// Startup TUN degradation (mesh-only). Set when StartTUN fails; cleared on
	// a later successful StartTUN. Exposed through the TUN status API so a
	// node never silently loses LAN egress.
	tunDegraded atomic.Bool
	tunLastErr  atomic.Value // string

	// desiredEnabled is the operator's intent (config + admin toggle). It is
	// owned by the process and consulted by the health loop so a toggle race
	// cannot re-enable a TUN the operator just disabled.
	desiredEnabled atomic.Bool

	// tunSrcTable records pre-SNAT source IPs from the read loop so the
	// netstack forwarder can display the original TUN source (see
	// mesh.TUNSrcTable). Nil until SetTUNSrcTable is called.
	tunSrcTable *mesh.TUNSrcTable

	mu sync.Mutex

	// TUN device state (optional, independent of stack)
	tunRunning bool           // TUN device is active
	tunCloseCh chan struct{}  // TUN goroutine exit signal
	tunWG      sync.WaitGroup // TUN goroutines (readLoop/writeLoop)

	// readLoopDead is set when readLoop exits for any reason other than a
	// requested stop (e.g. the adapter was detached underneath us). Without
	// it IsTUNRunning() would keep reporting a healthy TUN while no packets
	// are read, and the health loop would never recreate the device.
	readLoopDead atomic.Bool

	// packet counters for diagnostics
	readPackets  atomic.Uint64
	writePackets atomic.Uint64

	// stats notification with debounce
	statsNotifyMu    sync.Mutex
	statsNotifyTimer *time.Timer

	logMu sync.Mutex
	logs  []string

	meshWriteCh chan []byte // queue for async WriteMeshPacket to TUN device

	// preConnectCallback is called after bind (port allocated) but before connect (SYN sent).
	// Used for ModeBTable registration before the forwarder is triggered.
	preConnectCallback func(dstAddr tcpip.Address, dstPort, srcPort uint16)
}

// NewManager creates a new TUN engine. It does not start anything yet.
// Configuration is loaded from the database.
func NewManager() *Manager {
	tunConfig, err := db.GetTUNConfig()
	if err != nil {
		util.LogModuleWarn("tun", "failed to load TUN config from db: %v", err)
	}

	proxies, err := db.ListProxies()
	if err != nil {
		util.LogModuleWarn("tun", "failed to load proxies from db: %v", err)
	}

	m := &Manager{
		tunConfig: tunConfig,
		proxies:   proxies,
	}
	m.desiredEnabled.Store(tunConfig != nil && tunConfig.IsEnabled())
	return m
}

// DesiredTUNEnabled reports the operator's current intent (config + toggle).
func (e *Manager) DesiredTUNEnabled() bool { return e.desiredEnabled.Load() }

// SetDesiredTUNEnabled records the operator's intent before Start/Stop so the
// health loop cannot re-enable a TUN the operator disabled (or vice versa).
func (e *Manager) SetDesiredTUNEnabled(v bool) { e.desiredEnabled.Store(v) }

// SetDataDir sets the runtime data directory for persistent storage (e.g. DHCP leases).
func (e *Manager) SetDataDir(dir string) {
	e.dataDir = dir
}

// SetNetstack sets the mesh.Netstack instance for this engine.
// Must be called before Start().
func (e *Manager) SetNetstack(ns *mesh.Netstack) {
	e.netstack = ns
}

// SetTUNSrcTable installs the pre-SNAT source table the read loop registers
// into and the netstack consults for display source resolution.
func (e *Manager) SetTUNSrcTable(t *mesh.TUNSrcTable) {
	e.tunSrcTable = t
}

// GetNetstack returns the mesh.Netstack instance.
func (e *Manager) GetNetstack() *mesh.Netstack {
	return e.netstack
}

// SetPreConnectCallback sets a callback that is called after bind (port allocated)
// but before connect (SYN sent). Used for ModeBTable registration.
func (e *Manager) SetPreConnectCallback(callback func(dstAddr tcpip.Address, dstPort, srcPort uint16)) {
	e.preConnectCallback = callback
}

// Write writes data to the TUN device. Implements the WriteLoopDevice interface
// for mesh.Netstack.
func (e *Manager) Write(data []byte) (int, error) {
	e.mu.Lock()
	dev := e.device
	e.mu.Unlock()
	if dev == nil {
		return 0, fmt.Errorf("TUN device not available")
	}
	return dev.Write(data)
}

// ResolveDomain resolves a domain name by delegating to the netstack.
func (e *Manager) ResolveDomain(domain string) (net.IP, error) {
	if e.netstack == nil {
		return nil, fmt.Errorf("netstack not initialized")
	}
	return e.netstack.ResolveDomain(domain)
}

// ResolveDomainViaDNS resolves a domain name via a specific DNS server.
// Used by v2 mesh dialer to resolve domains via peer's DNS server.
func (e *Manager) ResolveDomainViaDNS(domain string, dnsServer net.IP) ([]net.IP, error) {
	if e.netstack == nil {
		return nil, fmt.Errorf("netstack not initialized")
	}
	return e.netstack.ResolveDomainViaDNS(domain, dnsServer)
}

// NetDial dials a connection through the netstack.
func (e *Manager) NetDial(network, addr string) (net.Conn, error) {
	if e.netstack == nil {
		return nil, fmt.Errorf("netstack not initialized")
	}
	return e.netstack.NetDial(network, addr)
}

// NetDialV2 dials a TCP connection with a per-endpoint RouteFunc for v2 proxy
// connections. The routeFunc is set on the endpoint before Connect, allowing
// the connection to bypass the stack-level RouteSelector.
func (e *Manager) NetDialV2(network, addr string, routeFunc func() stack.RouteDecision) (net.Conn, error) {
	if e.netstack == nil {
		return nil, fmt.Errorf("netstack not initialized")
	}
	return e.netstack.NetDialV2(network, addr, routeFunc)
}

// ConfigureMeshAddresses reconfigures the TUN engine to use mesh subnet addresses.
func (e *Manager) ConfigureMeshAddresses(subnet *net.IPNet) error {
	if e.netstack == nil {
		return fmt.Errorf("netstack not initialized")
	}
	if err := e.netstack.ConfigureMeshAddresses(subnet); err != nil {
		return err
	}
	// Store mesh subnet info for prefixLen calculation
	if subnet != nil {
		e.netstack.SetMeshSubnet(subnet)

		ip4 := subnet.IP.To4()
		ones, _ := subnet.Mask.Size()
		if ones > 28 {
			e.prefixLen = 24
		} else {
			e.prefixLen = 29
		}
		hostIP := net.IP{ip4[0], ip4[1], ip4[2], ip4[3] + 2}
		e.meshHostIP = hostIP
		util.LogModuleDebug("tun", "tun: mesh addresses: hostIP=%s prefixLen=%d", hostIP, e.prefixLen)
	}
	return nil
}

// meshWriteLoop consumes packets from meshWriteCh and writes them to the TUN device.
// Decouples mesh writes from callers to prevent blocking.
func (e *Manager) meshWriteLoop() {
	defer e.tunWG.Done()
	for {
		select {
		case <-e.tunCloseCh:
			return
		case data := <-e.meshWriteCh:
			e.mu.Lock()
			dev := e.device
			tunUp := e.tunRunning
			e.mu.Unlock()
			if !tunUp || dev == nil {
				continue
			}
			if _, err := dev.Write(data); err != nil {
				util.LogModuleWarn("tun", "tun: meshWriteLoop device.Write failed: %v", err)
			}
		}
	}
}

// WriteMeshPacket writes a raw IP packet directly to the TUN device so the OS
// kernel receives it as an incoming packet from the adapter.
func (e *Manager) WriteMeshPacket(data []byte) error {
	e.mu.Lock()
	tunUp := e.tunRunning
	e.mu.Unlock()

	if !tunUp {
		return fmt.Errorf("TUN not ready (running=%v)", tunUp)
	}
	if len(data) >= 20 {
		srcIP := net.IP(data[12:16])
		dstIP := net.IP(data[16:20])
		util.LogModuleDebug("tun", "tun: WriteMeshPacket %s -> %s len=%d", srcIP, dstIP, len(data))
	}

	// Queue for async write to TUN device
	dataCopy := make([]byte, len(data))
	copy(dataCopy, data)
	select {
	case e.meshWriteCh <- dataCopy:
		return nil
	default:
		return fmt.Errorf("meshWriteCh full, dropping packet")
	}
}

// AddMeshRoute adds a route for the mesh subnet through the TUN device.
// This is called when mesh is configured to ensure mesh-destined packets reach the TUN.
func (e *Manager) AddMeshRoute(subnet string) error {
	return e.AddMeshRoute(subnet)
}

// resolveForDirect resolves a domain name to IP addresses for DIRECT connections.
// It uses configured direct-nameserver if available, otherwise falls back to
// ResolveRouteAware which uses the original DNS servers captured at TUN startup.
func (e *Manager) ResolveForDirect(domain string) ([]net.IP, error) {
	var servers []string
	if e.tunConfig != nil {
		servers = e.tunConfig.DirectNameserverList()
	}
	if len(servers) > 0 {
		return resolveWithServers(domain, servers)
	}
	// Fallback: use captured original DNS servers
	ipStrs, err := dialer.ResolveRouteAware(domain)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	for _, ipStr := range ipStrs {
		if ip := net.ParseIP(ipStr); ip != nil {
			ips = append(ips, ip)
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no IP addresses resolved for %s", domain)
	}
	return ips, nil
}

// resolveWithServers resolves a domain using the specified DNS servers.
// It queries all servers concurrently and returns the first successful result.
// Sockets are bound to the interface determined by routing (excluding TUN interface).
func resolveWithServers(domain string, servers []string) ([]net.IP, error) {
	type result struct {
		ips []net.IP
		err error
	}
	ch := make(chan result, len(servers))

	bc := dialer.GetGlobalBindContext()

	// Shared context to cancel outstanding queries when first success arrives
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for _, server := range servers {
		go func(s string) {
			serverIP := net.ParseIP(s)
			r := &net.Resolver{
				PreferGo: true,
				Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
					d := net.Dialer{Timeout: 3 * time.Second}
					if bc != nil {
						d.Control = func(network, address string, c syscall.RawConn) error {
							return bc.BindSocket(c, serverIP)
						}
					}
					return d.DialContext(ctx, "udp", net.JoinHostPort(s, "53"))
				},
			}
			queryCtx, queryCancel := context.WithTimeout(ctx, 30*time.Second)
			defer queryCancel()
			ips, err := r.LookupIP(queryCtx, "ip4", domain)
			ch <- result{ips, err}
		}(server)
	}

	// Wait for first successful result or all failures
	var lastErr error
	for range servers {
		res := <-ch
		if res.err == nil && len(res.ips) > 0 {
			cancel() // Cancel remaining queries
			return res.ips, nil
		}
		lastErr = res.err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("all DNS servers failed for %s", domain)
}

// IsEnabled reports whether the TUN engine is active.
func (e *Manager) IsEnabled() bool {
	return e.netstack != nil && e.netstack.IsRunning()
}

// IsTUNRunning reports whether the TUN device is active.
func (e *Manager) IsTUNRunning() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.tunRunning
}

// TUNDeviceName returns the actual interface name assigned by the platform
// (tunN on Linux, utunN on Darwin, phaethontun on Windows), or "" when no
// device is currently held.
func (e *Manager) TUNDeviceName() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.device != nil {
		return e.device.Name()
	}
	return ""
}

// TUNDegraded reports whether the last StartTUN failed and the node is
// currently serving mesh-only while a background retry is pending.
func (e *Manager) TUNDegraded() bool { return e.tunDegraded.Load() }

// TUNLastError returns the last StartTUN error ("" when healthy).
func (e *Manager) TUNLastError() string {
	if v := e.tunLastErr.Load(); v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// MarkTUNDegraded records a runtime degradation (e.g. the device disappeared
// externally) so /api/tun and logs reflect it until a successful StartTUN.
func (e *Manager) MarkTUNDegraded(msg string) {
	e.tunDegraded.Store(true)
	e.tunLastErr.Store(msg)
}

// TUNReadLoopDead reports whether the packet-read loop exited unexpectedly
// while the manager still claims the TUN is running.
func (e *Manager) TUNReadLoopDead() bool { return e.readLoopDead.Load() }

// VerifyTUNState compares the cached TUN setup (address and split routes) with
// the live OS state. It never mutates anything. A nil/zero result means either
// TUN is not applied or the OS could not be enumerated (treated as unknown).
func (e *Manager) VerifyTUNState() (TUNStateIssue, string) {
	e.mu.Lock()
	rm := e.routeMgr
	ns := e.netstack
	e.mu.Unlock()
	if rm == nil || ns == nil {
		return TUNStateOK, ""
	}
	addr := ns.Addr()
	return rm.VerifyRuntime(net.IP(addr.AsSlice()).String())
}

// RepairTUNState re-applies a missing TUN address or split routes on the live
// device without recreating it, so a transient OS-side flush does not flap the
// mesh. Identity changes are rejected here; the health loop then falls back to
// a full StopTUN/StartTUN.
func (e *Manager) RepairTUNState() error {
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()

	e.mu.Lock()
	if e.state != tunRunningState || e.routeMgr == nil || e.netstack == nil {
		e.mu.Unlock()
		return fmt.Errorf("tun: not running")
	}
	rm := e.routeMgr
	addr := e.netstack.Addr()
	hostIP := net.IP(addr.AsSlice()).String()
	prefixLen := e.prefixLen
	e.mu.Unlock()

	return rm.Reassert(hostIP, prefixLen)
}

const maxTUNLogs = 32

func (e *Manager) logEvent(format string, args ...interface{}) {
	e.logMu.Lock()
	defer e.logMu.Unlock()
	msg := fmt.Sprintf(format, args...)
	e.logs = append(e.logs, msg)
	if len(e.logs) > maxTUNLogs {
		e.logs = e.logs[len(e.logs)-maxTUNLogs:]
	}
}

// Logs returns the most recent TUN engine event log entries.
func (e *Manager) Logs() []string {
	e.logMu.Lock()
	defer e.logMu.Unlock()
	out := make([]string, len(e.logs))
	copy(out, e.logs)
	return out
}

// notifyStatsChanged schedules a "tun" version bump with debounce.
// Called when packet counters or fakeIP stats change.
func (e *Manager) notifyStatsChanged() {
	e.statsNotifyMu.Lock()
	defer e.statsNotifyMu.Unlock()

	if e.statsNotifyTimer != nil {
		return // already scheduled
	}

	// Use 2-second debounce to avoid excessive API calls from rapidly changing counters
	e.statsNotifyTimer = time.AfterFunc(2*time.Second, func() {
		e.statsNotifyMu.Lock()
		e.statsNotifyTimer = nil
		e.statsNotifyMu.Unlock()

		db.BumpRuntimeVersion("tun")
	})
}

// RouteSnapshot returns the current route manager state.
func (e *Manager) RouteSnapshot() RouteSnapshot {
	e.mu.Lock()
	rm := e.routeMgr
	e.mu.Unlock()
	if rm == nil {
		return RouteSnapshot{
			Exclusions:   []string{},
			SplitTunnels: []string{},
		}
	}
	return rm.Snapshot()
}

// TUNInterfaceIndex returns the OS interface index of the phaethon TUN adapter.
// The watchdog uses this to bind its HTTP probe sockets directly to the TUN
// interface so probe traffic cannot bypass TUN.
func (e *Manager) TUNInterfaceIndex() int {
	e.mu.Lock()
	rm := e.routeMgr
	e.mu.Unlock()
	if rm == nil {
		return 0
	}
	return rm.TUNInterfaceIndex()
}

// PhysicalInterfaceIndex returns the OS interface index of the original default
// interface (before TUN was activated). The watchdog uses this to bind
// DNS queries to the original default interface, bypassing TUN split-tunnel routes.
func (e *Manager) PhysicalInterfaceIndex() int {
	e.mu.Lock()
	rm := e.routeMgr
	e.mu.Unlock()
	if rm == nil {
		return 0
	}
	return rm.DefaultIfaceIndex
}

// TUNInterfaceIP returns the IPv4 address assigned to the phaethon TUN adapter.
// The watchdog uses this as the source address for its HTTP probes so Windows
// routes the packets into the Wintun ring.
func (e *Manager) TUNInterfaceIP() net.IP {
	e.mu.Lock()
	rm := e.routeMgr
	e.mu.Unlock()
	if rm == nil {
		return nil
	}
	return rm.TUNInterfaceIP()
}

// TUNStats contains diagnostic statistics from the TUN engine.
type TUNStats struct {
	ReadPackets  uint64           `json:"readPackets"`
	WritePackets uint64           `json:"writePackets"`
	FakeIP       mesh.FakeIPStats `json:"fakeIP"`
}

// Stats returns a snapshot of the TUN engine diagnostic statistics.
func (e *Manager) Stats() TUNStats {
	s := TUNStats{
		ReadPackets:  e.readPackets.Load(),
		WritePackets: e.writePackets.Load(),
	}
	return s
}

// DHCPLeaseSnapshot returns the current DHCP lease list, or nil if DHCP is not running.
func (e *Manager) DHCPLeaseSnapshot() []DHCPLease {
	e.mu.Lock()
	srv := e.dhcpSrv
	e.mu.Unlock()
	if srv == nil {
		return nil
	}
	return srv.Leases()
}

// UpdateDHCPStaticBindings hot-updates the DHCP static bindings if the server is running.
func (e *Manager) UpdateDHCPStaticBindings(bindings []config.DHCPStaticBinding) {
	e.mu.Lock()
	srv := e.dhcpSrv
	e.mu.Unlock()
	if srv != nil {
		srv.UpdateStaticBindings(bindings)
	}
}

// StartStack starts the gVisor netstack (FakeIP, DNS hijacker, TCP/UDP forwarders).
// This is the core networking layer and should always be running.
// Note: Forwarder callbacks are set up by main_engine.go directly on the netstack.
func (e *Manager) StartStack() error {
	if e.netstack == nil {
		return fmt.Errorf("tun: netstack not set (call SetNetstack before Start)")
	}

	// Set writeLoop device and close channel. The close channel is the
	// netstack's own (only StopStack closes it): stopping TUN must NOT kill
	// the write loop, otherwise a subsequent start leaves egress dead (D8).
	// While TUN is stopped, Manager.Write reports "device not available" and
	// the loop keeps serving the stack.
	e.netstack.WriteLoopDevice = e
	e.netstack.WriteLoopCloseCh = func() <-chan struct{} {
		return e.netstack.CloseCh()
	}

	if err := e.netstack.Start(); err != nil {
		return fmt.Errorf("tun: start netstack: %w", err)
	}

	e.logEvent("gVisor netstack started")
	util.LogModuleDebug("tun", "gVisor netstack started")
	return nil
}

// StartTUN starts the TUN device, configures OS routes, and redirects system DNS.
// Requires StartStack() to be called first.
func (e *Manager) StartTUN() (err error) {
	defer func() {
		if err != nil {
			e.tunDegraded.Store(true)
			e.tunLastErr.Store(err.Error())
		} else {
			e.tunDegraded.Store(false)
			e.tunLastErr.Store("")
		}
	}()
	// Serialize the whole lifecycle: a concurrent Stop must never overlap
	// Start (D8). Taken before e.mu.
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()

	e.mu.Lock()
	if e.netstack == nil || !e.netstack.IsRunning() {
		e.mu.Unlock()
		return fmt.Errorf("stack not running, call StartStack() first")
	}
	if e.state != tunIdle {
		e.mu.Unlock()
		return fmt.Errorf("TUN is not idle (state=%d)", e.state)
	}
	e.state = tunStarting

	// Ensure admin privileges (Windows UAC auto-elevation)
	if err := EnsureAdminPrivileges(); err != nil {
		e.state = tunIdle
		e.mu.Unlock()
		e.logEvent("TUN ensure admin privileges failed: %v", err)
		connlog.Log("TUN", "SYSTEM", "", "", "", 0, nil, "fail", fmt.Errorf("admin privileges: %w", err))
		return err
	}

	// Restore persistent OS state from a previous abnormal exit (routes/DNS/
	// sysctl/iptables, or the Wintun adapter on Windows). The TUN interface
	// itself needs no name-based cleanup: on Linux/macOS it lives and dies with
	// this process's fd; Windows reuses/deletes its named adapter explicitly.
	CleanupResidual()

	// Create TUN device
	dev, err := CreateDevice()
	if err != nil {
		e.state = tunIdle
		e.mu.Unlock()
		e.logEvent("TUN create device failed: %v", err)
		connlog.Log("TUN", "SYSTEM", "", "", "", 0, nil, "fail", fmt.Errorf("create device: %w", err))
		return fmt.Errorf("tun: create device: %w", err)
	}
	e.device = dev

	// LAN/private subnets should bypass TUN to avoid breaking local network
	// connectivity. Proxy server exclusion routes are intentionally omitted:
	// outbound sockets are bound to the correct physical interface by the
	// dialer package, so proxy traffic does not loop back into TUN.
	e.routeMgr = NewRouteManager(dev.Name(), dev.GUID())
	bypassGateway := false
	if e.tunConfig != nil {
		bypassGateway = e.tunConfig.IsBypassGateway()
		if bypassGateway && !BypassGatewaySupported() {
			util.LogModuleWarn("tun", "bypass-gateway is not supported on %s; ignoring (Linux only)", runtime.GOOS)
			e.logEvent("bypass-gateway is not supported on %s; ignored (Linux only)", runtime.GOOS)
			bypassGateway = false
		}
	}
	if bypassGateway {
		e.routeMgr.bypassGateway = true
	}
	// On Windows the Wintun adapter LUID is available immediately; passing it in
	// avoids waiting for the TCP/IP stack to register the adapter by name.
	if luidGetter, ok := dev.(interface{ LUID() uint64 }); ok {
		e.routeMgr.SetTUNLUID(luidGetter.LUID())
	}
	e.routeMgr.SetExclusions(DefaultLANExclusions)

	addr := e.netstack.Addr()
	hostIP := net.IP(addr.AsSlice())
	if err := e.routeMgr.Setup(hostIP.String(), e.prefixLen); err != nil {
		e.logEvent("TUN setup routes failed: %v", err)
		connlog.Log("TUN", "SYSTEM", "", "", "", 0, nil, "fail", fmt.Errorf("setup routes: %w", err))
		// Roll back partially applied platform state (routes, sysctl,
		// iptables, weak-host) before closing the device (D8).
		e.routeMgr.TeardownForce()
		e.routeMgr = nil
		dev.Close()
		e.device = nil
		e.state = tunIdle
		e.mu.Unlock()
		return fmt.Errorf("tun: setup routes: %w", err)
	}

	// Inject the captured network context into the dialer package so all
	// outbound connections bind to the correct physical interface.
	dialer.SetGlobalBindContext(&dialer.BindContext{
		DefaultIfaceName:   e.routeMgr.DefaultIfaceName,
		DefaultIfaceIndex:  e.routeMgr.DefaultIfaceIndex,
		TUNLUID:            e.routeMgr.TUNLUID(),
		TUNIfaceName:       dev.Name(),
		OriginalDNSServers: e.routeMgr.OriginalDNSServers,
	})

	// Start TUN-level goroutines
	e.tunRunning = true
	e.state = tunRunningState
	e.readLoopDead.Store(false)
	e.tunCloseCh = make(chan struct{})
	e.meshWriteCh = make(chan []byte, 32768)
	e.mu.Unlock()

	e.tunWG.Add(1)
	go e.meshWriteLoop()

	e.tunWG.Add(1)
	go e.readLoop()

	// Redirect system DNS to the dedicated DNS address in the TUN subnet
	// so applications send queries that route through TUN to DNSHijacker.
	// Registration interface is platform-specific (dnsRegistrationIface):
	// Windows must register on the TUN adapter — registering on the physical
	// interface makes dnscache source queries from a physical address, and
	// Windows source-bound routing then egresses them via the physical
	// gateway, never reaching the hijacker (see
	// docs/issues/dns-source-constrained-routing.md). Darwin must register on
	// the physical service — its candidate filter excludes utun/tun devices,
	// so passing the TUN device name would silently no-op (6fa266e).
	dnsAddr := e.netstack.DNSAddr()
	dnsIP := net.IP(dnsAddr.AsSlice())
	dnsIface := dnsRegistrationIface(dev.Name(), e.routeMgr.DefaultIfaceName)
	if err := setSystemDNS(dnsIface, dnsIP.String()); err != nil {
		util.LogModuleWarn("tun", "tun: failed to set system dns: %v", err)
	}
	// Remember the interface that DNS was registered on: StopTUN must restore
	// the same one (Linux registers on the physical iface, not the TUN device).
	e.mu.Lock()
	e.dnsIface = dnsIface
	e.mu.Unlock()

	if e.proxies != nil {
		go dialer.PreWarmSSHProxies(e.proxies)
	}

	// Start DHCP server if bypass-gateway and DHCP are both enabled.
	if bypassGateway && e.tunConfig.IsDHCPEnabled() {
		ifaceName := ""
		if e.tunConfig.DHCP != nil && e.tunConfig.DHCP.Interface != "" {
			ifaceName = e.tunConfig.DHCP.Interface
		} else if e.routeMgr != nil {
			ifaceName = e.routeMgr.DefaultIfaceName
		}
		dnsAddr2 := e.netstack.DNSAddr()
		dnsIPIP := net.IP(dnsAddr2.AsSlice())
		srv, err := newDHCPServer(ifaceName, e.tunConfig.DHCP, dnsIPIP, e.dataDir)
		if err != nil {
			util.LogModuleWarn("tun", "dhcp: failed to create server: %v", err)
		} else if srv != nil {
			if err := srv.Start(); err != nil {
				util.LogModuleWarn("tun", "dhcp: failed to start: %v", err)
			} else {
				e.dhcpSrv = srv
				util.LogModuleDebug("tun", "dhcp: server started on %s", ifaceName)
			}
		}
	}

	// Bypass-gateway health: the setup itself lives in route_linux.go; this
	// loop re-asserts ip_forward + the existing FORWARD tuples after a restart
	// or a Docker/iptables flush. Without it, a partially failed startup can
	// leave LAN clients without egress until the next full restart.
	if bypassGateway {
		closeCh := e.tunCloseCh
		e.tunWG.Add(1)
		go func() {
			defer e.tunWG.Done()
			e.gatewayHealthLoop(closeCh)
		}()
	}

	e.logEvent("TUN device started on %s", dev.Name())
	connlog.Log("TUN", "SYSTEM", "", "", dev.Name(), 0, nil, "ok", nil)
	util.LogModuleDebug("tun", "TUN device started on %s", dev.Name())
	return nil
}

// gatewayHealthLoop keeps the bypass-gateway host rules present. The TUN setup
// installs them once; Docker/iptables restarts or a partially failed startup
// can drop them, so re-assert every 30s until the TUN stops.
func (e *Manager) gatewayHealthLoop(closeCh <-chan struct{}) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-closeCh:
			return
		case <-tick.C:
			e.mu.Lock()
			rm := e.routeMgr
			e.mu.Unlock()
			if rm != nil {
				rm.EnsureGatewayRules()
			}
		}
	}
}

// Start starts the gVisor netstack and optionally the TUN device.
// Convenience method equivalent to StartStack() + StartTUN() (if TUN is enabled).
// If TUN fails to start, the netstack continues running (mesh-only mode).
func (e *Manager) Start() error {
	if err := e.StartStack(); err != nil {
		return err
	}
	tunEnabled := e.tunConfig != nil && e.tunConfig.IsEnabled()
	if tunEnabled {
		if err := e.StartTUN(); err != nil {
			// TUN failed, but keep netstack running for mesh-only mode.
			// This is rare and operationally important (e.g. EMFILE): use
			// error so it is visible even with a global error log level.
			util.LogModuleError("tun", "========================================")
			util.LogModuleError("tun", "TUN initialization failed: %v", err)
			util.LogModuleError("tun", "Continuing in mesh-only mode (no TUN device)")
			util.LogModuleError("tun", "========================================")
			// Don't call StopStack() - netstack is still needed for mesh
			return nil
		}
	}
	return nil
}

// StopTUN stops the TUN device, restores routes and system DNS.
// The gVisor netstack continues running.
func (e *Manager) StopTUN() error {
	// Serialize with StartTUN/toggle: no WaitGroup Add may race this Wait (D8).
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()

	e.mu.Lock()
	if e.state != tunRunningState {
		e.mu.Unlock()
		return nil
	}
	e.state = tunStopping
	e.tunRunning = false
	close(e.tunCloseCh)
	dnsIface := e.dnsIface
	e.mu.Unlock()

	// Clear the global bind context so subsequent dials resume normal behavior.
	dialer.SetGlobalBindContext(nil)

	// Restore system DNS first while the TUN adapter still exists, using the
	// exact interface recorded at startup.
	if dnsIface == "" && e.device != nil {
		dnsIface = e.device.Name()
	}
	if dnsIface != "" {
		restoreSystemDNS(dnsIface)
	}

	// Stop DHCP server before tearing down routes.
	if e.dhcpSrv != nil {
		e.dhcpSrv.Stop()
		e.dhcpSrv = nil
	}

	// Teardown routes while the adapter still has a valid LUID/index.
	if e.routeMgr != nil {
		e.routeMgr.Teardown()
		e.routeMgr = nil
	}

	// Close device to unblock readLoop (stuck on ReceivePacket).
	// On Windows the Wintun adapter persists after Close, so remove it
	// explicitly (D19); on Linux/Darwin this is a no-op.
	if e.device != nil {
		devName := e.device.Name()
		e.device.Close()
		e.device = nil
		deleteTUNAdapter(devName)
	}

	// Wait for TUN goroutines to finish
	e.tunWG.Wait()

	e.mu.Lock()
	e.state = tunIdle
	e.dnsIface = ""
	e.mu.Unlock()

	e.logEvent("TUN device stopped")
	util.LogModuleDebug("tun", "TUN device stopped (netstack still running)")
	return nil
}

// StopStack stops the gVisor netstack (DNS hijacker, forwarders, etc.).
// Should be called after StopTUN() if TUN was running.
func (e *Manager) StopStack() error {
	if e.netstack == nil {
		return nil
	}

	if err := e.netstack.Stop(); err != nil {
		return err
	}

	e.logEvent("gVisor netstack stopped")
	util.LogModuleDebug("tun", "gVisor netstack stopped")
	return nil
}

// Stop tears down everything: TUN device and gVisor netstack.
// Convenience method equivalent to StopTUN() + StopStack().
func (e *Manager) Stop() error {
	e.StopTUN()
	e.StopStack()
	connlog.Log("TUN", "SYSTEM", "", "", "", 0, nil, "stopped", nil)
	return nil
}

// AddHTunnelEndpoint creates a link.Endpoint for an h_tunnel proxy.
// Delegates to the mesh.Netstack.
func (e *Manager) AddHTunnelEndpoint(proxyName string, peer mesh.PeerSender) error {
	if e.netstack == nil {
		return fmt.Errorf("netstack not initialized")
	}
	return e.netstack.AddHTunnelEndpoint(proxyName, peer)
}

// RemoveHTunnelEndpoint removes and closes the h_tunnel endpoint for a proxy.
func (e *Manager) RemoveHTunnelEndpoint(proxyName string) {
	if e.netstack != nil {
		e.netstack.RemoveHTunnelEndpoint(proxyName)
	}
}

// HTunnelEndpoint returns the h_tunnel endpoint for a proxy, or nil if not found.
func (e *Manager) HTunnelEndpoint(proxyName string) *mesh.HTunnelEndpoint {
	if e.netstack == nil {
		return nil
	}
	return e.netstack.HTunnelEndpoint(proxyName)
}

// readLoop reads IP packets from the TUN device and injects them into netstack.
func (e *Manager) readLoop() {
	util.LogModuleInfo("tun", "[TUN-READ] readLoop started")
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer func() {
		select {
		case <-e.tunCloseCh:
			// Requested stop (StopTUN/health loop): not a degradation.
		default:
			e.readLoopDead.Store(true)
			util.LogModuleError("tun", "[TUN] read loop exited unexpectedly")
		}
		e.tunWG.Done()
	}()
	readBuf := make([]byte, 2048)
	readErrs := 0
	for {
		select {
		case <-e.tunCloseCh:
			return
		default:
		}

		// Read into a temporary buffer first, then copy to a per-packet buffer
		// so netstack owns the data and cannot be overwritten by the next read.
		n, err := e.device.Read(readBuf)
		if err != nil {
			select {
			case <-e.tunCloseCh:
				return
			default:
				if errors.Is(err, ErrSessionClosed) {
					util.LogModuleError("tun", "tun: session closed, stopping read loop: %v", err)
					return
				}
				if errors.Is(err, syscall.EAGAIN) {
					continue
				}
				// Back off on persistent errors instead of spinning, and give
				// up after ~1s of consecutive failures so the health loop can
				// recreate the device instead of reading from a dead fd forever.
				readErrs++
				if readErrs >= 20 {
					util.LogModuleError("tun", "tun: read failed %d times in a row, stopping read loop: %v", readErrs, err)
					return
				}
				util.LogModuleWarn("tun", "tun: read error %d/20: %v", readErrs, err)
				select {
				case <-e.tunCloseCh:
					return
				case <-time.After(50 * time.Millisecond):
				}
				continue
			}
		}
		readErrs = 0
		if n == 0 {
			continue
		}
		e.readPackets.Add(1)

		// Diagnostic: log every packet entry to readLoop
		util.LogModuleDebug("tun", "[TUN-READ-ENTRY] packet #%d len=%d version=%d", e.readPackets.Load(), n, readBuf[0]>>4)
		e.notifyStatsChanged()

		// Debug: log every 1000th packet
		if e.readPackets.Load()%1000 == 0 {
			util.LogModuleDebug("tun", "[TUN-READ] packet #%d: version=%d len=%d firstByte=%02x", e.readPackets.Load(), readBuf[0]>>4, n, readBuf[0])
		}

		// Diagnostic: log ALL IPv4 packets unconditionally for debugging
		if n >= 20 && readBuf[0]>>4 == 4 { // IPv4
			dstIP := net.IP(readBuf[16:20])
			srcIP := net.IP(readBuf[12:16])
			proto := readBuf[9]
			// Always log with both old and new format to diagnose logging issue
			util.LogModuleDebug("tun", "[TUN-READ-ALL] src=%s dst=%s proto=%d len=%d", srcIP, dstIP, proto, n)
			util.LogModuleDebug("tun", "[TUN-READ] src=%s dst=%s proto=%d len=%d", srcIP, dstIP, proto, n)
			if dstIP.IsPrivate() || dstIP.IsLoopback() {
				// Log all packets to private/loopback addresses for debugging
				util.LogModuleDebug("tun", "[TUN-READ-PRIVATE] src=%s dst=%s proto=%d len=%d", srcIP, dstIP, proto, n)
			}
		}

		// Determine network protocol from the IP version field.
		var proto tcpip.NetworkProtocolNumber
		switch readBuf[0] >> 4 {
		case 4:
			proto = ipv4.ProtocolNumber
		case 6:
			proto = ipv6.ProtocolNumber
		default:
			util.LogModuleWarn("tun", "tun: dropped non-IP packet (version=%d)", readBuf[0]>>4)
			continue
		}

		// Log inbound packets for debugging. Cap total noise by only logging the
		// first 200 packets at info level; Fake-IP packets are always logged.
		if proto == ipv4.ProtocolNumber && n >= 20 {
			dstIP := net.IP(readBuf[16:20])
			srcIP := net.IP(readBuf[12:16]).String()
			ipProto := readBuf[9]
			if len(dstIP) >= 2 && ((dstIP[0] == 10 && dstIP[1] == 99) || (dstIP[0] == 172 && dstIP[1] == 30)) {
				// Phaethon diagnostic: always log 10.99.0.0/24 and 198.51.100.0/24 packets
				util.LogModuleDebug("tun", "[TUN-READ-TEST] packet #%d: %s -> %s proto=%d len=%d", e.readPackets.Load(), srcIP, dstIP, ipProto, n)
			} else if e.readPackets.Load() <= 200 {
				util.LogModuleDebug("tun", "tun read: %s -> %s (proto=%d len=%d)", srcIP, dstIP.String(), ipProto, n)
			}
		}

		pktBuf := getPooledPktBuf(n)
		copy(pktBuf, readBuf[:n])

		// Clamp the MSS a LAN peer advertises before it is forwarded into the
		// mesh: the overlay TUN MTU is smaller than the peer's NIC MTU, and a
		// forwarded flow never reaches a TCP endpoint that could derive it.
		mesh.ClampTCPSMSS(pktBuf[:n], OverlayMTU)

		// NAT is handled by gVisor iptables SNAT (configured in netstack)

		// Debug: log first TCP packets to see what readLoop receives
		if n >= 40 && pktBuf[0]>>4 == 4 && pktBuf[9] == 6 { // TCP
			dstIP := net.IP(pktBuf[16:20])
			srcIP := net.IP(pktBuf[12:16])
			dstPort := uint16(pktBuf[22])<<8 | uint16(pktBuf[23])
			srcPort := uint16(pktBuf[20])<<8 | uint16(pktBuf[21])
			hl := int(pktBuf[0]&0x0f) * 4
			flags := byte(0)
			if len(pktBuf) >= hl+14 {
				flags = pktBuf[hl+13]
			}
			flagStr := ""
			if flags&0x02 != 0 {
				flagStr += "S"
			}
			if flags&0x10 != 0 {
				flagStr += "A"
			}
			if flags&0x04 != 0 {
				flagStr += "R"
			}
			if flags&0x01 != 0 {
				flagStr += "F"
			}
			// Log first 5 packets, then every 100th packet; always log RST
			pktNum := e.readPackets.Load()
			if mesh.ForwardingTraceEnabled() && (flags&0x04 != 0 || pktNum < 5 || pktNum%100 == 0) {
				util.LogModuleDebug("tun", "[TCP-DEBUG] readLoop entry #%d: TCP %s:%d -> %s:%d flags=[%s]",
					pktNum, srcIP, srcPort, dstIP, dstPort, flagStr)
			}

			// Record the pre-SNAT source on the initial SYN so the netstack
			// forwarder can resolve the original TUN source for display.
			// Post-SNAT lookups key on VIP:port (SNAT rewrites IP only).
			if e.tunSrcTable != nil && flags&0x02 != 0 && flags&0x10 == 0 && flags&0x01 == 0 && flags&0x04 == 0 {
				e.tunSrcTable.Register(6, dstIP, dstPort, srcPort, srcIP)
			}
		}

		// Debug: log UDP packets (especially DNS queries to GIP)
		if n >= 28 && pktBuf[0]>>4 == 4 && pktBuf[9] == 17 { // UDP
			dstIP := net.IP(pktBuf[16:20])
			srcIP := net.IP(pktBuf[12:16])
			hl := int(pktBuf[0]&0x0f) * 4
			if n >= hl+4 {
				srcPort := uint16(pktBuf[hl])<<8 | uint16(pktBuf[hl+1])
				dstPort := uint16(pktBuf[hl+2])<<8 | uint16(pktBuf[hl+3])
				// UDP has no first-packet marker; Register is idempotent per
				// key so per-packet calls reduce to a cheap existence check.
				if e.tunSrcTable != nil {
					e.tunSrcTable.Register(17, dstIP, dstPort, srcPort, srcIP)
				}
				if mesh.ForwardingTraceEnabled() {
					pktNum := e.readPackets.Load()
					util.LogModuleInfo("tun", "[UDP-DEBUG] readLoop entry #%d: UDP %s:%d -> %s:%d len=%d",
						pktNum, srcIP, srcPort, dstIP, dstPort, n)
				}
			}
		}

		// Traceroute support: decrement TTL at this routing checkpoint (卡口2)
		// If TTL=0 after decrement, manually generate ICMP Time Exceeded.
		if proto == ipv4.ProtocolNumber && n >= 20 {
			oldTTL := pktBuf[8]
			newTTL := mesh.DecrementIPTTL(pktBuf)
			if newTTL == 0 {
				srcIP := net.IP(pktBuf[12:16])
				dstIP := net.IP(pktBuf[16:20])
				util.LogModuleInfo("tun", "[TRACEROUTE] readLoop: TTL expired (was %d), generating ICMP: %s -> %s",
					oldTTL, srcIP, dstIP)
				// Manually generate ICMP Time Exceeded
				// ICMP source = destination IP (fallback), destination = source of received packet
				localVIP := dstIP // fallback
				icmpPkt := mesh.GenerateICMPTimeExceeded(localVIP, pktBuf)
				if icmpPkt != nil {
					// NAT handled by gVisor iptables
					// Write ICMP back to TUN
					e.mu.Lock()
					dev := e.device
					e.mu.Unlock()
					if dev != nil {
						if _, err := dev.Write(icmpPkt); err != nil {
							util.LogModuleWarn("tun", "[TRACEROUTE] readLoop: failed to write ICMP to TUN: %v", err)
						} else {
							util.LogModuleDebug("tun", "[TRACEROUTE] readLoop: wrote ICMP to TUN")
						}
					}
				}
				pktBufPool.Put(pktBuf[:0])
				continue
			}
		}

		// D27: mesh destination with no usable route (link down / topology not
		// converged). Answer ICMP host-unreachable and count it, instead of
		// injecting a packet the stack can only silently drop.
		if proto == ipv4.ProtocolNumber && n >= 20 && e.netstack != nil {
			dstIP := net.IP(pktBuf[16:20])
			if e.netstack.IsMeshUnreachable(dstIP) {
				e.netstack.MeshUnreachableDrops.Add(1)
				icmpPkt := mesh.GenerateICMPDestUnreachable(dstIP, pktBuf)
				e.mu.Lock()
				dev := e.device
				e.mu.Unlock()
				if dev != nil && icmpPkt != nil {
					if _, err := dev.Write(icmpPkt); err != nil {
						util.LogModuleWarn("tun", "[MESH-UNREACH] write ICMP to TUN fail: %v", err)
					}
				}
				pktBufPool.Put(pktBuf[:0])
				continue
			}
		}

		if e.netstack != nil && e.netstack.LinkEP() != nil {
			e.injectPacket(proto, pktBuf, n)
		}
		pktBufPool.Put(pktBuf[:0])
	}
}

// injectPacket wraps packet injection with proper resource cleanup.
// Using defer in this method ensures PacketBuffer is always released,
// even if InjectInbound panics.
func (e *Manager) injectPacket(proto tcpip.NetworkProtocolNumber, pktBuf []byte, n int) {
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(pktBuf)})
	defer pkt.DecRef()

	// Don't call NetworkHeader().Consume() here - gVisor's parse.IPv4 will do it
	// Debug: log injection of DNS packets
	if proto == ipv4.ProtocolNumber && n >= 28 && pktBuf[9] == 17 { // UDP
		dstIP := net.IP(pktBuf[16:20])
		srcIP := net.IP(pktBuf[12:16])
		hl := int(pktBuf[0]&0x0f) * 4
		if n >= hl+4 {
			dstPort := uint16(pktBuf[hl+2])<<8 | uint16(pktBuf[hl+3])
			if dstPort == 53 && mesh.ForwardingTraceEnabled() {
				util.LogModuleInfo("tun", "[INJECT-DEBUG] Injecting DNS packet: %s -> %s:%d", srcIP, dstIP, dstPort)
			}
		}
	}
	mesh.TraceForwarding("tun_preinject", pktBuf, "len=%d", len(pktBuf))
	e.netstack.LinkEP().InjectInbound(proto, pkt)
}
