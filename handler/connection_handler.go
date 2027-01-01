package handler

import (
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"phaethon/config"
	"phaethon/connlog"
	"phaethon/db"
	"phaethon/dialer"
	"phaethon/e2e"
	"phaethon/util"

	"phaethon/mesh"
)

// AdminHandler can serve a single network connection directly.
// Implemented by admin.AdminServer to allow bypassing the OS network stack.
type AdminHandler interface {
	ServeConn(conn net.Conn)
}

// SSHHandler serves SSH connections handed over directly (nodeID.phn:22),
// same single-conn pattern as AdminHandler. Implemented by server.SSHServer.
type SSHHandler interface {
	ServeConn(conn net.Conn)
}

// E2EHandler serves the mesh-internal E2E handshake connection. The connection
// carries only capabilities + confirmation; data uses the sealed data plane.
type E2EHandler interface {
	ServeE2EConn(conn net.Conn, srcAddr string, srcPort int, dstAddr string, dstPort int)
}

// ConnectionHandler manages TCP and UDP connection handling for the mesh network.
// It is responsible for rule matching, proxy dialing, and connection relaying.
// This separates connection handling logic from TUN device I/O (which remains in tun.Manager).
type ConnectionHandler struct {
	// Fake-IP pool for domain restoration
	fakeIP *mesh.FakeIPPool

	// Mesh node identity
	localMeshNodeID string
	localMeshVIPs   map[string]bool

	// Admin handler for local node domains
	adminHandler AdminHandler

	// SSH handler for nodeID.phn:22 (built-in SSH service, netstack-terminated)
	sshHandler SSHHandler

	// E2E handshake handler (mesh-internal control port)
	e2eHandler E2EHandler

	// Mode B table for proxy entry connection tracking
	modeBTable *mesh.ModeBTable

	// TUN config for DNS resolution
	tunConfig *config.TUNConfig

	// meshNetwork is the configured fabric CIDR. An address inside it without a
	// route means the owner is offline/unknown and must not be proxied outward.
	meshNetwork *net.IPNet

	// Callback functions
	isMeshIP func(ip net.IP) bool
	// isMeshUnreachable reports whether ip belongs to a mesh subnet that
	// currently has no usable next-hop route (offline peer / unconverged
	// topology). Such destinations must be rejected before any dial.
	isMeshUnreachable func(ip net.IP) bool
	// isLocalSubnetIP reports whether ip belongs to a subnet owned by THIS
	// node. Only these addresses may be served locally: a mesh address owned by
	// another node must never be terminated by our console just because the
	// packet reached us (e.g. the owner is offline and a peer received it).
	isLocalSubnetIP  func(ip net.IP) bool
	resolveForDirect func(domain string) ([]net.IP, error)
	localConsoleAddr string
}

// ConnectionHandlerConfig holds the configuration for creating a ConnectionHandler.
type ConnectionHandlerConfig struct {
	FakeIP            *mesh.FakeIPPool
	LocalMeshNodeID   string
	LocalMeshVIPs     map[string]bool
	AdminHandler      AdminHandler
	ModeBTable        *mesh.ModeBTable
	TUNConfig         *config.TUNConfig
	MeshNetwork       *net.IPNet
	IsMeshIP          func(ip net.IP) bool
	IsMeshUnreachable func(ip net.IP) bool
	IsLocalSubnetIP   func(ip net.IP) bool
	ResolveForDirect  func(domain string) ([]net.IP, error)
	LocalConsoleAddr  string
}

// NewConnectionHandler creates a new ConnectionHandler with the given configuration.
func NewConnectionHandler(cfg ConnectionHandlerConfig) *ConnectionHandler {
	return &ConnectionHandler{
		fakeIP:            cfg.FakeIP,
		localMeshNodeID:   cfg.LocalMeshNodeID,
		localMeshVIPs:     cfg.LocalMeshVIPs,
		adminHandler:      cfg.AdminHandler,
		modeBTable:        cfg.ModeBTable,
		tunConfig:         cfg.TUNConfig,
		meshNetwork:       cfg.MeshNetwork,
		isMeshIP:          cfg.IsMeshIP,
		isMeshUnreachable: cfg.IsMeshUnreachable,
		isLocalSubnetIP:   cfg.IsLocalSubnetIP,
		resolveForDirect:  cfg.ResolveForDirect,
		localConsoleAddr:  cfg.LocalConsoleAddr,
	}
}

// SetAdminHandler updates the admin handler for local node domain connections.
func (h *ConnectionHandler) SetAdminHandler(handler AdminHandler) {
	h.adminHandler = handler
}

// SetSSHHandler updates the SSH handler for nodeID.phn:22 connections.
func (h *ConnectionHandler) SetSSHHandler(handler SSHHandler) {
	h.sshHandler = handler
}

// SetE2EHandler installs the E2E handshake handler.
func (h *ConnectionHandler) SetE2EHandler(handler E2EHandler) {
	h.e2eHandler = handler
}

// HandleTCPConn handles an incoming TCP connection from the netstack forwarder.
// It performs rule matching, proxy dialing, and relays data between the connection and the target.
func (h *ConnectionHandler) HandleTCPConn(conn net.Conn, srcAddr string, srcPort int, dstAddr string, dstPort int, inbound string, modeBMapping *config.Mapping) {
	if inbound == "" {
		inbound = "TUN"
	}
	// Compute correlation ID for trace linking
	corrID := fmt.Sprintf("%s:%d->%s:%d", srcAddr, srcPort, dstAddr, dstPort)
	util.LogModuleInfo("handler", "[HANDLECONN-ENTRY] [%s] handleConn START - inbound=%s modeB=%v", corrID, inbound, modeBMapping != nil)
	util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] handleConn called", corrID)
	defer func() {
		util.LogModuleInfo("handler", "[HANDLECONN-EXIT] [%s] handleConn END", corrID)
		conn.Close()
	}()

	// Check if this is a Fake-IP: restore original domain.
	var domain string
	if h.fakeIP != nil {
		if d := h.fakeIP.LookupDomain(dstAddr); d != "" {
			domain = d
			util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] fake-ip lookup: %s -> %s", corrID, dstAddr, domain)
		} else {
			util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] fake-ip lookup: %s -> (no domain)", corrID, dstAddr)
			// Add diagnostic: dump all fake-IP mappings
			if h.fakeIP != nil {
				stats := h.fakeIP.Stats()
				util.LogModuleInfo("handler", "[TCP-DEBUG] [%s] fake-ip pool stats: domainCount=%d realIPCacheCount=%d",
					corrID, stats.DomainCount, stats.RealIPCacheCount)
			}
		}
	} else {
		util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] fakeIP is nil", corrID)
	}

	// Check if this is a local mesh nodeID domain (nodeID.phn → 127.0.0.1)
	var localNodeDomain bool
	util.LogModuleInfo("handler", "[TCP-DEBUG] [%s] localNodeDomain check: domain=%q localMeshNodeID=%q", corrID, domain, h.localMeshNodeID)
	if domain != "" && h.localMeshNodeID != "" {
		expectedDomain := h.localMeshNodeID + ".phn"
		if domain == expectedDomain {
			localNodeDomain = true
			util.LogModuleInfo("handler", "[TCP-DEBUG] [%s] local mesh nodeID domain MATCH: %s == %s -> will serve via admin handler", corrID, domain, expectedDomain)
		} else {
			util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] domain %s != expected %s", corrID, domain, expectedDomain)
		}
	} else {
		util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] localNodeDomain check skipped: domain=%q localMeshNodeID=%q", corrID, domain, h.localMeshNodeID)
	}

	// Local mesh service fallbacks: VIP, console LIP (subnet+9) and any
	// assigned node subnet. These apply only to address-form destinations: a
	// destination restored from the fake-IP pool (domain != "") is a proxied
	// domain target and must proceed to rule matching. Fake-IPs are allocated
	// inside the node's own subnet, so treating them as mesh addresses sent
	// every proxied connection to the local console.
	if !localNodeDomain {
		if kind := h.localMeshServiceKind(dstAddr, domain); kind != "" {
			localNodeDomain = true
			util.LogModuleInfo("handler", "[HANDLECONN-LOCAL-%s] [%s] dstAddr %s is local mesh %s -> will serve via admin handler",
				strings.ToUpper(kind), corrID, dstAddr, kind)
		}
	}

	connID := util.NextConnID()

	// A dst inside the fake-IP alloc range with no mapping means the client is
	// using a stale fake-IP (pool was reset, e.g., node restart). Close right
	// away instead of direct-dialing a dead address for ~20s; the client's
	// retry re-resolves DNS and gets the fresh fake-IP.
	if domain == "" && h.fakeIP != nil {
		if ip := net.ParseIP(dstAddr); ip != nil && h.fakeIP.InAllocRange(ip) {
			util.LogModuleWarn("handler", "[MESH] [%s] [%s] stale fake-IP dst=%s:%d src=%s rejected (no pool mapping, node restarted?)",
				corrID, connID, dstAddr, dstPort, srcAddr)
			return
		}
	}

	// Diagnostic: log Mode B connections prominently
	if modeBMapping != nil {
		util.LogModuleInfo("handler", "[TCP-DIAG] [%s] [%s] Mode B conn: src=%s dst=%s:%d mapping=%s inbound=%s",
			corrID, connID, srcAddr, dstAddr, dstPort, modeBMapping.Name, inbound)
	}

	// EARLY RETURN: If this is a local mesh node domain, serve via admin handler immediately.
	// Skip rule matching entirely - local mesh domains should NEVER be proxied.
	if localNodeDomain {
		util.LogModuleInfo("handler", "[HANDLECONN-LOCAL] [%s] ENTER localNodeDomain branch (early return)", connID)

		// Built-in service dispatch (console LIP only):
		//   22  → built-in SSH
		//   443 → built-in console
		// Only the node's console LIP exposes them; other addresses in our own
		// subnet are terminated locally but must not impersonate the console.
		// Every other port (including the admin listener's configured port, by
		// default 39999) is dialed through the node's own OS network stack, so
		// the OS-level listeners keep behaving as before. The admin port is
		// configurable, so it is intentionally not hard-coded here.
		builtin := h.servesBuiltinService(dstAddr)
		switch {
		case builtin && dstPort == e2e.ControlPort:
			if h.e2eHandler != nil {
				util.LogModuleInfo("handler", "[HANDLECONN-LOCAL-E2E] [%s] serving E2E handshake (dstPort=%d)", connID, dstPort)
				h.e2eHandler.ServeE2EConn(conn, srcAddr, srcPort, dstAddr, dstPort)
			} else {
				util.LogModuleInfo("handler", "[HANDLECONN-LOCAL-E2E] [%s] E2E not enabled on this node, closing", connID)
			}
			return
		case builtin && dstPort == builtinSSHPort:
			if h.sshHandler != nil {
				util.LogModuleInfo("handler", "[HANDLECONN-LOCAL-SSH] [%s] serving via ssh handler (dstPort=22)", connID)
				rec := connlog.Start(inbound, "TCP", srcAddr, domain).WithConn(connID, srcPort).
					Resolve("localhost", dstPort, &config.MatchResult{ProxyName: "LOCAL-SSH"})
				rec.Establish(connID, nil, false)
				h.sshHandler.ServeConn(conn)
				rec.Close()
				return
			}
		case builtin && dstPort == builtinConsolePort:
			if h.adminHandler != nil {
				util.LogModuleInfo("handler", "[TCP-DEBUG] [%s] [%s] localNodeDomain=true, serving via admin handler directly (bypassing OS network stack)", corrID, connID)
				util.LogModuleInfo("handler", "[HANDLECONN-LOCAL-ADMIN] [%s] serving via admin handler", connID)
				rec := connlog.Start(inbound, "TCP", srcAddr, domain).WithConn(connID, srcPort).
					Resolve("localhost", dstPort, &config.MatchResult{ProxyName: "LOCAL"})
				rec.Establish(connID, nil, false)
				h.adminHandler.ServeConn(conn)
				rec.Close()
				return
			}
		default:
			util.LogModuleInfo("handler", "[HANDLECONN-LOCAL] [%s] port %d is not a built-in service on mesh domain %q, dialing local OS stack", connID, dstPort, domain)
		}
		// Fallback: dial localhost via OS network stack
		localIP := dialer.GetLocalIPForDial(nil)
		dialAddr := localIP.String()
		util.LogModuleInfo("handler", "[TCP-DEBUG] [%s] [%s] localNodeDomain=true, dialing local %s:%d (bypassing proxy)", corrID, connID, dialAddr, dstPort)
		targetConn, err := dialer.DialRouteAware("tcp", net.JoinHostPort(dialAddr, strconv.Itoa(dstPort)))
		if err != nil {
			util.LogModuleWarn("handler", "[%s] [%s] [%s] local dial %s:%d fail: %v", corrID, inbound, connID, dialAddr, dstPort, err)
			util.LogModuleInfo("handler", "[HANDLECONN-LOCAL-FAIL] [%s] local dial FAILED: %v", connID, err)
			return
		}
		util.LogModuleInfo("handler", "[HANDLECONN-LOCAL-SUCCESS] [%s] local dial SUCCESS", connID)
		defer targetConn.Close()
		// Start relay
		util.LogModuleInfo("handler", "[TCP-DEBUG] [%s] relay started: %s:%d -> localhost:%d", connID, srcAddr, srcPort, dstPort)
		relay(conn, targetConn)
		return
	}

	if !relaySlots.tryAcquire() {
		util.LogModuleWarn("handler", "[%s] [%s] active relay limit reached (max=%d), rejecting %s:%d",
			inbound, connID, relaySlots.max, dstAddr, dstPort)
		return
	}
	defer relaySlots.release()

	// A fabric address with no owner route means the peer is offline or not yet
	// learned. Reject it here: pushing it through proxy rules would try to dial
	// a mesh address outward and hang or fail confusingly.
	if h.isUnroutableMeshDst(dstAddr, domain) {
		util.LogModuleWarn("handler", "[%s] [%s] mesh dst %s has no route (peer offline/unknown); rejecting", inbound, connID, dstAddr)
		return
	}

	// Use domain for rule matching (so domain-based rules work).
	matchAddr := dstAddr
	if domain != "" {
		matchAddr = domain
	}

	req := config.NewConnectRequest("tcp", matchAddr, dstPort)
	var proxy *config.Proxy
	var matchResult *config.MatchResult
	matchMapping := TUNMapping
	if modeBMapping != nil {
		matchMapping = modeBMapping
	}
	var err error
	util.LogModuleInfo("handler", "[HANDLECONN-RESOLVE] [%s] calling db.ResolveMatch for %s:%d mapping=%s", corrID, matchAddr, dstPort, matchMapping.Name)
	req, proxy, matchResult, err = db.ResolveMatch(req, matchMapping.Name)
	if err != nil {
		util.LogModuleWarn("handler", "[%s] tcp resolve match failed: %v", corrID, err)
		return
	}
	util.LogModuleInfo("handler", "[HANDLECONN-RESOLVED] [%s] ResolveMatch done: proxy=%v matchResult=%v", corrID, proxy != nil, matchResult != nil)
	if proxy != nil {
		util.LogModuleInfo("handler", "[HANDLECONN-PROXY] [%s] rule match: %s:%d -> proxy=%s type=%s v2=%v", corrID, matchAddr, dstPort, proxy.Name, proxy.Type, proxy.V2)
		util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] rule match: %s:%d -> proxy=%s type=%s", corrID, matchAddr, dstPort, proxy.Name, proxy.Type)
	} else {
		util.LogModuleInfo("handler", "[HANDLECONN-DIRECT] [%s] rule match: %s:%d -> DIRECT (no proxy matched)", corrID, matchAddr, dstPort)
		util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] rule match: %s:%d -> DIRECT (no proxy matched)", corrID, matchAddr, dstPort)
	}

	// Use the (possibly redirected) destination from Resolving
	resolvedAddr := req.DstAddr
	resolvedPort := req.DstPort
	rec := connlog.Start(inbound, "TCP", srcAddr, matchAddr).WithConn(connID, srcPort).Resolve(resolvedAddr, resolvedPort, matchResult)
	defer rec.Close()

	var targetConn net.Conn

	// A rule matched but its target could not be resolved (the proxy is gone or
	// the group has no available member). Fail loudly instead of silently
	// falling through to a direct dial.
	if matchResult != nil && proxy == nil {
		matchErr := fmt.Errorf("rule %q matched %q, but it has no available proxy member", matchResult.Rule, matchResult.ProxyName)
		util.LogModuleWarn("handler", "[%s] [%s] %s:%d matched rule %q -> %q but no proxy available (group empty or proxy missing)", corrID, connID, resolvedAddr, resolvedPort, matchResult.Rule, matchResult.ProxyName)
		rec.Fail(matchErr)
		return
	}

	if proxy != nil && strings.ToUpper(proxy.Type) == config.ProxyREJECT {
		util.LogModuleDebug("handler", "[%s] [%s] [%s] %s:%d -> REJECTED", corrID, inbound, connID, resolvedAddr, resolvedPort)
		rec.Reject()
		return
	}

	if localNodeDomain {
		util.LogModuleInfo("handler", "[HANDLECONN-LOCAL] [%s] ENTER localNodeDomain branch", connID)
		// Direct admin handler: bypass OS network stack entirely
		if h.adminHandler != nil {
			util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] [%s] localNodeDomain=true, serving via admin handler directly (bypassing OS network stack)", corrID, connID)
			util.LogModuleInfo("handler", "[HANDLECONN-LOCAL-ADMIN] [%s] serving via admin handler", connID)
			rec.SetDialAddr("localhost").Establish(connID, proxy, false)
			h.adminHandler.ServeConn(conn)
			return
		}
		// Fallback: dial localhost via OS network stack
		localIP := dialer.GetLocalIPForDial(nil)
		dialAddr := localIP.String()
		util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] [%s] localNodeDomain=true, dialing local %s:%d (bypassing proxy)", corrID, connID, dialAddr, resolvedPort)
		targetConn, err = dialer.DialRouteAware("tcp", net.JoinHostPort(dialAddr, strconv.Itoa(resolvedPort)))
		if err != nil {
			util.LogModuleWarn("handler", "[%s] [%s] [%s] local dial %s:%d fail: %v", corrID, inbound, connID, dialAddr, resolvedPort, err)
			util.LogModuleInfo("handler", "[HANDLECONN-LOCAL-FAIL] [%s] local dial FAILED: %v", connID, err)
			rec.SetDialAddr(dialAddr).Fail(err)
			return
		}
		util.LogModuleInfo("handler", "[HANDLECONN-LOCAL-SUCCESS] [%s] local dial SUCCESS", connID)
		rec.SetDialAddr(dialAddr)
	} else if proxy != nil && strings.ToUpper(proxy.Type) != config.ProxyDIRECT {
		util.LogModuleInfo("handler", "[HANDLECONN-PROXY-DIAL] [%s] ENTER proxy dial branch: proxy=%s type=%s dst=%s:%d v2=%v", connID, proxy.Name, proxy.Type, resolvedAddr, resolvedPort, proxy.V2)
		targetConn, err = dialer.ChainDialWithID(proxy, resolvedAddr, resolvedPort, connID)
		if err != nil {
			util.LogModuleWarn("handler", "[%s] [%s] dial %s:%d via %s fail: %v", inbound, connID, resolvedAddr, resolvedPort, proxy.Name, err)
			util.LogModuleInfo("handler", "[HANDLECONN-PROXY-FAIL] [%s] proxy dial FAILED: %v", connID, err)
			rec.Fail(err)
			return
		}
		util.LogModuleInfo("handler", "[HANDLECONN-PROXY-SUCCESS] [%s] proxy dial SUCCESS", connID)
		util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] proxy dial success", connID)
	} else {
		util.LogModuleInfo("handler", "[HANDLECONN-DIRECT-DIAL] [%s] ENTER direct dial branch: resolvedAddr=%s resolvedPort=%d", connID, resolvedAddr, resolvedPort)
		// Direct dial: resolvedAddr may be the original domain or a resolver-rewritten
		// host (IP or domain). If it is still a domain, resolve it; if it is an IP,
		// dial it directly.
		dialAddr := resolvedAddr
		if net.ParseIP(dialAddr) == nil {
			// Resolve the real IP for DIRECT connections.
			util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] resolving %s for DIRECT dial", connID, dialAddr)
			if h.resolveForDirect == nil {
				util.LogModuleWarn("handler", "[%s] [%s] resolveForDirect callback is nil", corrID, connID)
				rec.Fail(fmt.Errorf("resolveForDirect callback not set"))
				return
			}
			ips, err := h.resolveForDirect(dialAddr)
			if err != nil || len(ips) == 0 {
				util.LogModuleWarn("handler", "[%s] [%s] resolve %s fail: %v", inbound, connID, dialAddr, err)
				rec.Fail(err)
				return
			}
			// Prefer IPv4
			for _, ip := range ips {
				if ip4 := ip.To4(); ip4 != nil {
					dialAddr = ip4.String()
					break
				}
			}
			util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] resolved %s -> %s", connID, resolvedAddr, dialAddr)
		}
		rec.SetDialAddr(dialAddr)
		// Phaethon patch #13: Mesh IP destinations use mesh routing (MeshDial)
		// instead of OS network stack direct dial. Mesh destinations (the
		// configured mesh network, 100.0.0.0/8 by default) are not routable via
		// the OS network stack; they must go through the mesh network's gVisor
		// netstack.
		if ip := net.ParseIP(dialAddr); ip != nil && h.isMeshIP != nil && h.isMeshIP(ip) {
			if h.isMeshUnreachable != nil && h.isMeshUnreachable(ip) {
				err := fmt.Errorf("mesh destination %s has no route", dialAddr)
				util.LogModuleWarn("handler", "[%s] [%s] mesh dial %s:%d rejected: %v", inbound, connID, dialAddr, resolvedPort, err)
				rec.Fail(err)
				return
			}
			util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] mesh IP detected: %s, using MeshDial", connID, dialAddr)
			var fwdKey string
			targetConn, fwdKey, err = dialer.MeshDial(dialAddr, resolvedPort, srcAddr, inbound, modeBMapping)
			if err != nil {
				util.LogModuleWarn("handler", "[%s] [%s] mesh dial %s:%d fail: %v", inbound, connID, dialAddr, resolvedPort, err)
				rec.Fail(err)
				return
			}
			rec.SetVia(meshEgressNode(net.ParseIP(srcAddr), ip)).SetFwdKey(fwdKey)
			util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] mesh dial success, starting relay", connID)
		} else {
			util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] dialing tcp %s:%d", connID, dialAddr, resolvedPort)
			targetConn, err = dialer.DialRouteAware("tcp", net.JoinHostPort(dialAddr, fmt.Sprintf("%d", resolvedPort)))
			if err != nil {
				util.LogModuleWarn("handler", "[%s] [%s] direct dial %s:%d fail: %v", inbound, connID, dialAddr, resolvedPort, err)
				rec.Fail(err)
				return
			}
			util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] direct dial success, starting relay", connID)
		}
	}
	defer targetConn.Close()

	util.LogModuleDebug("handler", "[TCP-DEBUG] [%s] relay started: %s:%d -> %s", connID, resolvedAddr, resolvedPort, proxyDesc(proxy))
	rec.Establish(connID, proxy, proxy.IsDirect())
	relay(conn, targetConn)
}

// localMeshServiceKind classifies dstAddr as a local mesh service address:
// "vip" (any local VIP), "console" (subnet+9 LIP) or "subnet" (a subnet owned
// by this node). domain is the fake-IP restoration result: a non-empty domain
// always means a proxied domain target, never a local mesh service.
//
// Only addresses this node actually owns qualify. Using the whole mesh CIDR
// here made any peer's address terminate on whichever node received the
// packet, so an offline node's console URL silently showed another node's
// console.
// isUnroutableMeshDst reports dst is inside the fabric CIDR but has no owner
// route (offline/unknown peer). Such destinations must be rejected rather than
// treated as ordinary targets and pushed into proxy rules.
func (h *ConnectionHandler) isUnroutableMeshDst(dstAddr, domain string) bool {
	if domain != "" || h.meshNetwork == nil {
		return false
	}
	ip := net.ParseIP(dstAddr)
	if ip == nil || !h.meshNetwork.Contains(ip) {
		return false
	}
	if h.isMeshIP != nil && h.isMeshIP(ip) {
		if h.isMeshUnreachable == nil || !h.isMeshUnreachable(ip) {
			return false
		}
		return true
	}
	// Addresses in the fake-IP allocation range are handled by the stale
	// fake-IP check that runs before this guard.
	if h.fakeIP != nil && h.fakeIP.InAllocRange(ip) {
		return false
	}
	return true
}

// servesBuiltinService reports whether dst is the console LIP, the only address
// that exposes the built-in SSH/console/E2E services.
func (h *ConnectionHandler) servesBuiltinService(dstAddr string) bool {
	return h.localConsoleAddr != "" && dstAddr == h.localConsoleAddr
}

func (h *ConnectionHandler) localMeshServiceKind(dstAddr, domain string) string {
	if domain != "" {
		return ""
	}
	if h.localMeshVIPs != nil && h.localMeshVIPs[dstAddr] {
		return "vip"
	}
	if h.localConsoleAddr != "" && dstAddr == h.localConsoleAddr {
		return "console"
	}
	if h.isLocalSubnetIP != nil {
		if ip := net.ParseIP(dstAddr); ip != nil && h.isLocalSubnetIP(ip) {
			return "subnet"
		}
	}
	return ""
}

// HandleUDPConn handles an incoming UDP connection from the netstack forwarder.
// It performs rule matching, proxy dialing, and relays datagrams between the connection and the target.
func (h *ConnectionHandler) HandleUDPConn(netstackConn net.Conn, srcAddr string, dstAddr string, dstPort int, inbound string, modeBMapping *config.Mapping) {
	if inbound == "" {
		inbound = "TUN"
	}
	if !relaySlots.tryAcquire() {
		util.LogModuleWarn("handler", "[%s] active relay limit reached (max=%d), rejecting UDP %s:%d",
			inbound, relaySlots.max, dstAddr, dstPort)
		return
	}
	defer relaySlots.release()

	// Check if this is a Fake-IP: restore original domain.
	var domain string
	if h.fakeIP != nil {
		if d := h.fakeIP.LookupDomain(dstAddr); d != "" {
			domain = d
			util.LogModuleDebug("handler", "mesh: udp fake-ip %s -> %s", dstAddr, domain)
		}
	}

	// Check if this is a local mesh nodeID domain (nodeID.phn → 127.0.0.1)
	var localNodeDomain bool
	if domain != "" && h.localMeshNodeID != "" {
		expectedDomain := h.localMeshNodeID + ".phn"
		if domain == expectedDomain {
			localNodeDomain = true
			util.LogModuleDebug("handler", "mesh: local mesh nodeID domain detected (udp): %s -> 127.0.0.1", domain)
		}
	}

	connID := util.NextConnID()

	// Extract the client source port from the netstack connection's remote
	// address (post-SNAT view) so the record/log correlation key is complete.
	var srcPort int
	if host, port, splitErr := net.SplitHostPort(netstackConn.RemoteAddr().String()); splitErr == nil {
		if p, parseErr := strconv.Atoi(port); parseErr == nil {
			srcPort = p
			if srcAddr == "" {
				srcAddr = host
			}
		}
	}

	// Use domain for rule matching (so domain-based rules work).
	matchAddr := dstAddr
	if domain != "" {
		matchAddr = domain
	}

	req := config.NewConnectRequest("udp", matchAddr, dstPort)
	var proxy *config.Proxy
	var matchResult *config.MatchResult
	matchMapping := TUNMapping
	if modeBMapping != nil {
		matchMapping = modeBMapping
	}
	var err error
	req, proxy, matchResult, err = db.ResolveMatch(req, matchMapping.Name)
	if err != nil {
		util.LogModuleWarn("handler", "[%s] udp resolve match failed: %v", inbound, err)
		return
	}

	resolvedAddr := req.DstAddr
	resolvedPort := req.DstPort
	rec := connlog.Start(inbound, "UDP", srcAddr, matchAddr).WithConn(connID, srcPort).Resolve(resolvedAddr, resolvedPort, matchResult)
	defer rec.Close()

	// Same as the TCP path: a matched rule whose target cannot be resolved must
	// fail instead of silently degrading to DIRECT.
	if matchResult != nil && proxy == nil {
		matchErr := fmt.Errorf("rule %q matched %q, but it has no available proxy member", matchResult.Rule, matchResult.ProxyName)
		util.LogModuleWarn("handler", "[%s] [%s] udp %s:%d matched rule %q -> %q but no proxy available (group empty or proxy missing)", inbound, connID, resolvedAddr, resolvedPort, matchResult.Rule, matchResult.ProxyName)
		rec.Fail(matchErr)
		return
	}

	if proxy != nil && strings.ToUpper(proxy.Type) == config.ProxyREJECT {
		util.LogModuleDebug("handler", "[%s] [%s] udp %s:%d -> REJECTED", inbound, connID, resolvedAddr, resolvedPort)
		rec.Reject()
		return
	}

	var targetConn net.PacketConn
	var dialIP net.IP

	if proxy != nil && strings.ToUpper(proxy.Type) != config.ProxyDIRECT {
		targetConn, err = dialer.ChainUDPDial(proxy)
		if err != nil {
			util.LogModuleWarn("handler", "[%s] [%s] udp dial %s:%d via %s fail: %v", inbound, connID, resolvedAddr, resolvedPort, proxy.Name, err)
			rec.Fail(err)
			return
		}
		dialIP = net.ParseIP(resolvedAddr)
	} else {
		// Direct dial: resolvedAddr may be the original domain or a resolver-rewritten
		// host (IP or domain). If it is still a domain, resolve it; if it is an IP,
		// dial it directly.
		dialIP = net.ParseIP(resolvedAddr)
		if localNodeDomain {
			// Local mesh nodeID domain: connect to localhost
			dialIP = net.ParseIP("127.0.0.1")
			util.LogModuleDebug("handler", "[%s] [%s] udp local mesh nodeID domain: %s -> %s", inbound, connID, domain, dialIP)
		} else if dialIP == nil {
			// Resolve the real IP for DIRECT connections.
			if h.resolveForDirect == nil {
				util.LogModuleWarn("handler", "[%s] [%s] resolveForDirect callback is nil", inbound, connID)
				rec.Fail(fmt.Errorf("resolveForDirect callback not set"))
				return
			}
			ips, err := h.resolveForDirect(resolvedAddr)
			if err != nil || len(ips) == 0 {
				util.LogModuleWarn("handler", "[%s] [%s] udp resolve %s fail: %v", inbound, connID, resolvedAddr, err)
				rec.Fail(err)
				return
			}
			// Prefer IPv4
			for _, ip := range ips {
				if ip4 := ip.To4(); ip4 != nil {
					dialIP = ip4
					break
				}
			}
			util.LogModuleDebug("handler", "[%s] [%s] udp resolved %s -> %s for DIRECT", inbound, connID, resolvedAddr, dialIP)
		}
		targetConn, err = dialer.ListenPacketBoundTo("udp", "", dialIP)
		if err != nil {
			util.LogModuleWarn("handler", "[%s] [%s] udp direct dial %s:%d fail: %v", inbound, connID, resolvedAddr, resolvedPort, err)
			rec.SetDialAddr(dialIP.String()).Fail(err)
			return
		}
		rec.SetDialAddr(dialIP.String())
	}
	defer targetConn.Close()

	// Use the resolved IP for the destination address.
	dstUDPAddr := &net.UDPAddr{IP: dialIP, Port: resolvedPort}
	util.LogModuleDebug("handler", "[%s] [%s] udp %s:%d -> %s", inbound, connID, resolvedAddr, resolvedPort, proxyDesc(proxy))
	rec.Establish(connID, proxy, proxy.IsDirect())

	relayUDP(netstackConn, targetConn, dstUDPAddr)
}

// TUNMapping is a special mapping that represents traffic entering through
// the TUN interface. Rules can use "#TUN" suffix to target TUN traffic.
var TUNMapping = &config.Mapping{Name: "TUN", Type: "tun"}

// Built-in service ports on a mesh domain (<nodeid>.phn).
//
//	22  → built-in SSH (server.SSHServer, netstack-terminated)
//	443 → built-in console (admin handler, served in-process)
//
// These two ports bypass the OS network stack. Any other port on a mesh domain
// is dialed through the node's OS stack (see HandleTCPConn), so OS listeners —
// notably the admin port, which defaults to 39999 but is configurable — remain
// reachable through the node domain without a hard-coded alias.
const (
	builtinSSHPort     = 22
	builtinConsolePort = 443
)

// meshEgressNode resolves the mesh egress node ID for a mesh-IP destination
// (display-only "via" label), using the real client source so the label matches
// the source-aware selection. Empty when the resolver is unwired or the
// destination is not mesh-routed.
func meshEgressNode(srcIP, dstIP net.IP) string {
	if dialer.GlobalMeshEgressFunc == nil {
		return ""
	}
	return dialer.GlobalMeshEgressFunc(srcIP, dstIP)
}

// proxyDesc returns a human-readable description of the proxy for logging.
func proxyDesc(p *config.Proxy) string {
	if p == nil || strings.EqualFold(p.Type, config.ProxyDIRECT) {
		return "DIRECT"
	}
	return p.Name
}

// relayCopyBufSize bounds one target.Read/conn.Write step. gVisor's TCP Write
// returns only after the whole chunk has been accepted into the send buffer,
// and the buffer frees at cwnd*MSS/RTT. At a collapsed cwnd (single digits)
// and a ~2 s RTT that is only a few KB/s, so a 32 KiB chunk can take >10 s.
// The relay cannot read the target while that write is blocked, and an
// upstream with a 10 s no-progress timeout (send_timeout) then closes the
// connection. A 4 KiB step keeps the next target read within ~1-3 s even in
// that state, at a negligible syscall cost at normal throughput.
const (
	relayCopyBufSize = 4 * 1024

	defaultMaxActiveRelays  = 3000
	defaultRelayIdleTimeout = 30 * time.Minute
)

var (
	relaySlots            = newRelayLimiter(relayMaxActiveFromEnv())
	relayIdleTimeout      = relayIdleTimeoutFromEnv()
	relayIdlePollInterval = 30 * time.Second
)

// relayLimiter is the process-wide active relay fuse. It bounds memory when
// a routing/retry storm would otherwise accumulate unbounded hung relays.
type relayLimiter struct {
	max    int64
	active atomic.Int64
}

func newRelayLimiter(max int64) *relayLimiter {
	if max <= 0 {
		max = defaultMaxActiveRelays
	}
	return &relayLimiter{max: max}
}

func (l *relayLimiter) tryAcquire() bool {
	for {
		cur := l.active.Load()
		if cur >= l.max {
			return false
		}
		if l.active.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (l *relayLimiter) release() {
	l.active.Add(-1)
}

func relayMaxActiveFromEnv() int64 {
	if v := strings.TrimSpace(os.Getenv("PHAETHON_MAX_RELAYS")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return defaultMaxActiveRelays
}

func relayIdleTimeoutFromEnv() time.Duration {
	if v := strings.TrimSpace(os.Getenv("PHAETHON_RELAY_IDLE_TIMEOUT_SECONDS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return defaultRelayIdleTimeout
}

// relay copies data bidirectionally between conn and target.
// Idle connections with no data in either direction for relayIdleTimeout are
// closed by a watchdog (safety fuse; TCP keepalive alone cannot reclaim hung
// relays promptly). Direction policy: a clean EOF on one side propagates via
// CloseWrite so half-close semantics survive (Close fallback); any real
// read/write error hard-closes both sides so the blocked reverse direction
// unblocks and the caller's deferred cleanup (gVisor endpoints) runs.
func relay(conn, target net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)

	// Direction diagnostics: same shape as util.Relay so GG (trojan ingress,
	// util.RelayWithRateLimit) and VM (mesh ingress, this function) can be
	// compared line by line when a connection freezes.
	pair := relayPairSummary(conn, target)

	var lastActive atomic.Int64
	lastActive.Store(time.Now().UnixNano())
	touch := func() { lastActive.Store(time.Now().UnixNano()) }

	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			conn.Close()
			target.Close()
		})
	}

	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		timeout := relayIdleTimeout
		if timeout <= 0 {
			return
		}
		interval := relayIdlePollInterval
		if interval <= 0 {
			interval = 30 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if time.Since(time.Unix(0, lastActive.Load())) > timeout {
					util.LogModuleInfo("relay", "[%s] idle for %v, closing both", pair, timeout)
					closeBoth()
					return
				}
			case <-stopWatch:
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		buf := make([]byte, relayCopyBufSize)
		var total int64
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				touch()
				if _, werr := target.Write(buf[:n]); werr != nil {
					util.LogModuleInfo("relay", "[%s] left->right write fail bytes=%d err=%v, closing both", pair, total, werr)
					closeBoth()
					return
				}
				touch()
				total += int64(n)
			}
			if err != nil {
				if err == io.EOF {
					util.LogModuleDebug("relay", "[%s] left->right io.Copy done bytes=%d (EOF), half-closing dst", pair, total)
					util.CloseWriteOrClose(target)
				} else {
					util.LogModuleInfo("relay", "[%s] left->right read fail bytes=%d err=%v, closing both", pair, total, err)
					closeBoth()
				}
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		buf := make([]byte, relayCopyBufSize)
		var total int64
		for {
			n, err := target.Read(buf)
			if n > 0 {
				touch()
				if _, werr := conn.Write(buf[:n]); werr != nil {
					util.LogModuleInfo("relay", "[%s] right->left write fail bytes=%d err=%v, closing both", pair, total, werr)
					closeBoth()
					return
				}
				touch()
				total += int64(n)
			}
			if err != nil {
				if err == io.EOF {
					util.LogModuleDebug("relay", "[%s] right->left io.Copy done bytes=%d (EOF), half-closing dst", pair, total)
					util.CloseWriteOrClose(conn)
				} else {
					util.LogModuleInfo("relay", "[%s] right->left read fail bytes=%d err=%v, closing both", pair, total, err)
					closeBoth()
				}
				return
			}
		}
	}()

	wg.Wait()
}

// relayPairSummary renders "local|remote<->local|remote" for relay diagnostics,
// matching util.Relay's log shape.
func relayPairSummary(conn, target net.Conn) string {
	one := func(c net.Conn) string {
		if c == nil {
			return "<nil>"
		}
		la, ra := "", ""
		if a := c.LocalAddr(); a != nil {
			la = a.String()
		}
		if a := c.RemoteAddr(); a != nil {
			ra = a.String()
		}
		return la + "|" + ra
	}
	return one(conn) + "<->" + one(target)
}

// UDP flows have no protocol-level close. Without an idle timeout, an idle
// QUIC/DNS flow keeps its netstack endpoint and its OS target socket forever;
// a bypass gateway accumulates thousands of them until the fd limit is hit
// (observed on QG: 4052 UDP sockets / 4095 fd). Poll with a deadline so an
// idle flow releases both sides; active flows just refresh the deadline.
const (
	udpFlowIdleTimeout  = 5 * time.Minute
	udpFlowPollInterval = 30 * time.Second
)

// relayUDP copies datagrams between the netstack UDP connection and the target
// PacketConn, preserving datagram boundaries. An idle flow (no packet in either
// direction for udpFlowIdleTimeout) is closed so OS sockets are reclaimed.
// UDP has no half-close: any direction exiting closes both sides so the
// blocked reverse direction unblocks and the caller's deferred cleanup runs.
func relayUDP(netstackConn net.Conn, targetConn net.PacketConn, dstAddr *net.UDPAddr) {
	const bufSize = 65535

	var lastActive atomic.Int64
	lastActive.Store(time.Now().UnixNano())
	touch := func() { lastActive.Store(time.Now().UnixNano()) }
	idle := func() bool {
		return time.Since(time.Unix(0, lastActive.Load())) > udpFlowIdleTimeout
	}
	var closeOnce sync.Once
	closeAll := func() {
		closeOnce.Do(func() {
			netstackConn.Close()
			targetConn.Close()
		})
	}
	// Watchdog is independent of SetReadDeadline support: closing the conns
	// unblocks both readers even if the netstack wrapper ignores deadlines.
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		ticker := time.NewTicker(udpFlowPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if idle() {
					util.LogModuleDebug("handler", "UDP flow idle for %v, closing", udpFlowIdleTimeout)
					closeAll()
					return
				}
			case <-stopWatch:
				return
			}
		}
	}()

	var wg sync.WaitGroup
	wg.Add(2)

	// netstack -> target
	go func() {
		defer wg.Done()
		buf := make([]byte, bufSize)
		for {
			n, err := netstackConn.Read(buf)
			if n > 0 {
				touch()
				if _, werr := targetConn.WriteTo(buf[:n], dstAddr); werr != nil {
					closeAll()
					return
				}
			}
			if err != nil {
				closeAll()
				return
			}
		}
	}()

	// target -> netstack
	go func() {
		defer wg.Done()
		buf := make([]byte, bufSize)
		for {
			n, _, err := targetConn.ReadFrom(buf)
			if n > 0 {
				touch()
				if _, werr := netstackConn.Write(buf[:n]); werr != nil {
					closeAll()
					return
				}
			}
			if err != nil {
				closeAll()
				return
			}
		}
	}()

	wg.Wait()
}
