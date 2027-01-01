package mesh

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"phaethon/config"
	"phaethon/util"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// ForwarderCallbacks provides the connection handling callbacks for TCP and UDP
// forwarders. These are set by the TUN engine so that the netstack can delegate
// connection handling without importing the tun package.
type ForwarderCallbacks struct {
	HandleTCPConn func(conn net.Conn, srcAddr string, srcPort int, dstAddr string, dstPort int, inbound string, modeBMapping *config.Mapping)
	HandleUDPConn func(conn net.Conn, srcAddr, dstAddr string, dstPort int, inbound string, modeBMapping *config.Mapping)
	// ResolveOriginalSrc resolves the original source IP from the NAT table.
	// proto is 6 for TCP, 17 for UDP. dstIP/dstPort identify the flow's
	// destination; the SNAT target rewrites only the source IP (to the VIP),
	// so the source port still matches the pre-SNAT registration.
	ResolveOriginalSrc func(proto int, srcIP net.IP, dstIP net.IP, dstPort uint16, srcPort uint16) (net.IP, bool)
	// LookupModeB looks up a Mode B registration by destination.
	// proto is 6 for TCP, 17 for UDP.
	LookupModeB func(proto int, dstIP net.IP, dstPort, srcPort uint16) (clientAddr, inbound string, mapping *config.Mapping)
	// IsMeshIP reports whether an IP belongs to a node's assigned mesh subnet
	// (LSDB ownership), not the configured network pool.
	IsMeshIP func(ip net.IP) bool
	// StatsNotify is called when packet counters change.
	StatsNotify func()
}

// Netstack manages the gVisor netstack, link endpoint, and h_tunnel endpoints.
// It is created once and shared with the TUN engine for device I/O.
type Netstack struct {
	mu sync.Mutex

	ns     *stack.Stack
	linkEP *channel.Endpoint

	// Multi-NIC architecture (design §1.1)
	meshMgr       *MeshManager  // Mesh manager for routing decisions
	linkNextNICID atomic.Uint64 // Next NIC ID for link NICs (starting at 2)
	ipipPolicy    *ipipPolicy   // legacy plaintext IPIP admission (E2E required)

	// Multi-link load balancing: round-robin across links to the same node
	linkSelectMu  sync.Mutex
	linkSelectIdx map[string]int // per-node round-robin index

	// Addresses derived from mesh subnet
	addr    tcpip.Address // hostIP (.2) - TUN adapter OS side
	dnsAddr tcpip.Address // GIP (.3) - netstack internal, DNS, proxy socket source
	addrSet bool

	// Running state
	running bool
	closeCh chan struct{}
	wg      sync.WaitGroup

	// h_tunnel netstack endpoints (one per h_tunnel proxy, uplink via HTTP)
	htunnelMu        sync.RWMutex
	htunnelEndpoints map[string]*HTunnelEndpoint
	htunnelNextNICID atomic.Uint64

	// DNS and FakeIP
	dnsHijacker *DNSHijacker
	fakeIPPool  *FakeIPPool

	// Mode B (proxy entry) connection tracking
	modeBTable *ModeBTable

	// Local mesh node identity
	localMeshNodeID string
	localMeshVIPs   map[string]bool

	// Stats notification (debounced)
	statsNotifyMu    sync.Mutex
	statsNotifyTimer *time.Timer

	// Forwarder callbacks
	callbacks *ForwarderCallbacks

	// TUN source table: pre-SNAT original source IPs registered by the TUN
	// read loop, consulted by acceptTCP/acceptUDP when no explicit
	// ResolveOriginalSrc callback is installed.
	tunSrcTable *TUNSrcTable

	// selectRoute is the SelectRouteFunc installed into the RouteSelector.
	// Stored so MeshEgressNode can re-run the same decision for display
	// purposes (connlog "via" field) without touching the stack.
	selectRoute SelectRouteFunc

	// Pre-connect callback for Mode B registration
	preConnectCallback func(dstAddr tcpip.Address, dstPort, srcPort uint16)

	// WriteLoopDevice is the TUN device for writeLoop to write packets to.
	// Set by the TUN engine.
	WriteLoopDevice interface {
		Write(data []byte) (int, error)
	}

	// WriteLoopCloseCh returns the close channel for writeLoop cancellation.
	// Set by the TUN engine.
	WriteLoopCloseCh func() <-chan struct{}

	// Mesh subnet for writeLoop routing decisions
	meshSubnet *net.IPNet

	// Mesh-related callbacks (interceptor removed in phase 2)
	isLocalMeshVIP func(ip net.IP) bool
	isMeshIPFunc   func(ip net.IP) bool

	// FakeIP reverse lookup for diagnostics
	lookupDomainFunc func(ip string) string

	// TCP keepalive settings
	tcpKeepalive *config.MeshTCPKeepalive

	// Packet counters for diagnostics
	ReadPackets  atomic.Uint64
	WritePackets atomic.Uint64
	// TunWriteDrops counts host-facing packets lost because the TUN write
	// failed (e.g. oversized packet vs the 1500 device MTU). Previously
	// logged-only; now counted for /api/mesh visibility.
	TunWriteDrops atomic.Uint64
	// WriteLoopNonIPv4Drops counts egress packets dropped for not being IPv4.
	WriteLoopNonIPv4Drops atomic.Uint64
	// WriteLoopNoDeviceDrops counts egress packets dropped when no TUN device
	// is attached.
	WriteLoopNoDeviceDrops atomic.Uint64
	// MeshUnreachableDrops counts packets whose destination belongs to the mesh
	// network but had no usable route (D27). The upper layer sees a fast failure
	// instead of the packet silently disappearing into the local stack.
	MeshUnreachableDrops atomic.Uint64
}

// NewNetstack creates a new Netstack instance.
func NewNetstack() *Netstack {
	n := &Netstack{
		htunnelEndpoints: make(map[string]*HTunnelEndpoint),
	}
	// Link NIC IDs start at 2: NIC 1 = TUN (VIP/GIP bound), NIC 2+ = per-peer
	// Link NICs (design §1.1). meshEP is retired.
	n.linkNextNICID.Store(2)
	return n
}

// Stack returns the underlying gVisor stack.
func (n *Netstack) Stack() *stack.Stack {
	return n.ns
}

// LinkEP returns the channel link endpoint.
func (n *Netstack) LinkEP() *channel.Endpoint {
	return n.linkEP
}

// SetMeshManager sets the mesh manager for route decisions and peer Link NICs.
func (n *Netstack) SetMeshManager(meshMgr *MeshManager) {
	n.meshMgr = meshMgr // Store for RouteSelector
	if meshMgr != nil {
		// Mesh-internal = belongs to an assigned node subnet (LSDB ownership),
		// never the configured pool. Used by handler/dial classification too.
		n.isMeshIPFunc = meshMgr.IsMeshSubnetAddress
	}
	// Set route change callback to invalidate cached RouteSelector decisions (per design §2.5).
	if meshMgr != nil {
		meshMgr.SetOnRouteChange(func() {
			n.ns.ClearRouteDecisionCache()
		})

		// Configure RouteSelector for dynamic routing decisions per design §2.3.
		// LocalStack applies consistently to FindRoute and handleValidatedPacket;
		// EgressNIC/NeedIPIP select ordinary outgoing paths.
		if n.ns != nil && n.meshSubnet != nil {
			// Calculate local VIP and EIP
			localVIP := CalculateVIP(n.meshSubnet)
			localEIP := CalculateEIP(n.meshSubnet)

			// Get FakeIP pool for fakeIP checking (defensive match)
			fakeIPPool := meshMgr.GetFakeIPPool()

			// Create RouteSelector configuration
			routeSelectorCfg := &RouteSelectorConfig{
				// Local subnet (/16 e.g.) — branch 1: covers VIP/GIP/hostIP/fakeIP/EIP.
				LocalSubnet: n.meshSubnet,
				LocalVIP:    tcpip.AddrFrom4Slice(localVIP),
				LocalGIP:    n.dnsAddr,
				IsFakeIP: func(ip net.IP) bool {
					if fakeIPPool == nil {
						return false
					}
					// InAllocRange (not Contains): the pool range starts at the
					// subnet base, so Contains would classify the reserved
					// infrastructure addresses (hostIP/VIP/GIP/EIP) as fakeIP.
					return fakeIPPool.InAllocRange(ip)
				},
				// SelectRoute covers both branches 2 (mesh) and 3 (non-mesh
				// advertised). NeedIPIP=true signals branch 3. Stored on n so
				// MeshEgressNode can re-run the identical decision for display.
				SelectRoute: n.selectRouteFunc(meshMgr),
				// D27: mesh destination without a usable route is dropped and
				// counted instead of being absorbed as an unknown local target.
				IsMeshSubnet: meshMgr.IsMeshSubnetAddress,
				OnMeshUnreachable: func(dst net.IP) {
					n.MeshUnreachableDrops.Add(1)
					if n.callbacks.StatsNotify != nil {
						n.callbacks.StatsNotify()
					}
					util.LogModuleWarn("route", "[SELECT-ROUTE] dst=%s mesh unreachable (no route to mesh destination)", dst)
				},
			}

			// Store the decision callback so MeshEgressNode can re-run the
			// identical routing decision for display-only connlog labeling.
			n.selectRoute = routeSelectorCfg.SelectRoute

			// Create and set RouteSelector
			routeSelector := NewRouteSelector(routeSelectorCfg)
			n.ns.SetRouteSelector(routeSelector)
			// IPIP outer source = local EIP (design §4.2); EIP is a tunnel
			// identity only, never bound to a NIC.
			n.ns.SetIPIPSourceAddress(tcpip.AddrFrom4Slice(localEIP))
			// IPIP route MTU = inner budget, so MSS/fragmentation come from
			// the stack instead of a hard-coded clamp.
			n.ns.SetIPIPInnerMTU(InnerMTU)
			// Register IPIP tunnel protocol handler for decapsulation.
			// The handler maintains its own state (local EIP) and decapsulates
			// IPIP packets when outer destination matches local EIP.
			if n.ipipPolicy == nil {
				n.ipipPolicy = &ipipPolicy{}
			}
			ipipHandler := newIPIPTunnelProtocol(tcpip.AddrFrom4Slice(localEIP), n.ipipPolicy)
			n.ns.RegisterTunnelProtocol(ipipHandler)
			util.LogModuleInfo("netstack", "netstack: RouteSelector configured (VIP=%s, EIP=%s)", localVIP, localEIP)
		}
	}
}

// V2RouteLookup resolves a proxy name to its peer's LinkNIC ID and subnet.
// Injected by main at startup to avoid mesh→p2p circular import.
// Returns (linkNICID, peerSubnet, legMTU, true) on success, (0, nil, 0, false)
// if not found.
var V2RouteLookup func(proxyName string) (linkNICID tcpip.NICID, peerSubnet *net.IPNet, legMTU uint16, ok bool)

// CreateV2RouteFunc creates a per-endpoint route callback for v2 proxy connections.
// The returned function produces a stack.RouteDecision matching the existing
// RouteSelector pattern: LinkNIC from the peer's LinkNIC, EgressEIP from
// CalculateEIP(peerSubnet), NeedIPIP=true.
func CreateV2RouteFunc(proxyName string) func() stack.RouteDecision {
	// While the link is down the stack re-invokes this callback on every
	// packet. Remember the failure briefly so a routeless endpoint neither
	// takes the p2p manager lock per packet nor logs one line per packet.
	var retryAfter atomic.Int64
	return func() stack.RouteDecision {
		if time.Now().UnixNano() < retryAfter.Load() {
			return stack.RouteDecision{}
		}
		fail := func(format string, args ...any) stack.RouteDecision {
			retryAfter.Store(time.Now().Add(time.Second).UnixNano())
			util.LogModuleError("netstack", format, args...)
			return stack.RouteDecision{}
		}
		if V2RouteLookup == nil {
			return fail("[V2-ROUTE] V2RouteLookup not initialized for proxy=%s", proxyName)
		}
		linkNICID, peerSubnet, legMTU, ok := V2RouteLookup(proxyName)
		if !ok || peerSubnet == nil {
			return fail("[V2-ROUTE] lookup failed for proxy=%s ok=%v peerSubnet=%v", proxyName, ok, peerSubnet)
		}
		if linkNICID == 0 {
			return fail("[V2-ROUTE] invalid linkNICID=0 for proxy=%s", proxyName)
		}
		eip := CalculateEIP(peerSubnet)
		util.LogModuleInfo("netstack", "[V2-ROUTE] proxy=%s linkNICID=%d peerSubnet=%s eip=%s legMTU=%d", proxyName, linkNICID, peerSubnet, eip, legMTU)
		return stack.RouteDecision{
			EgressNIC: linkNICID,
			EgressEIP: tcpip.AddrFrom4Slice(eip),
			NeedIPIP:  true,
			InnerMTU:  InnerBudgetForPath(legMTU),
			Cacheable: true,
		}
	}
}

// CreateLinkNIC creates a new LinkNIC for a peer link (design §5.6).
// Called by MeshManager when P2P layer establishes a link.
// The sender is the PeerSender that this LinkNIC will use to send packets.
// Returns the created LinkNIC and any error.
func (n *Netstack) CreateLinkNIC(sender PeerSender, nodeID string, peerSubnet *net.IPNet) (*LinkNIC, error) {
	if n.ns == nil {
		return nil, fmt.Errorf("netstack not initialized")
	}

	nicID := tcpip.NICID(n.linkNextNICID.Add(1))
	linkNIC := NewLinkNIC(nicID, sender, nodeID, peerSubnet)
	if sender != nil {
		linkNIC.SetLegMTU(sender.GetLegMTU())
	}

	if err := n.ns.CreateNIC(nicID, linkNIC); err != nil {
		return nil, fmt.Errorf("failed to create NIC %d: %v", nicID, err)
	}
	n.ns.SetNICName(nicID, fmt.Sprintf("link_%s", nodeID))

	// Link NICs: promiscuous so inbound frames destined for our bound
	// addresses (GIP/VIP/fakeIP, none bound on the Link NIC itself) are
	// locally delivered via temp endpoints. Forwarding is inherited from
	// defaultForwardingEnabled (enabled for v4/v6 in initStack).
	n.ns.SetPromiscuousMode(nicID, true)
	_ = n.ns.SetSpoofing(nicID, true)

	util.LogModuleInfo("netstack", "[NETSTACK] created Link NIC %d for peer %s (subnet %s)", nicID, nodeID, peerSubnet)
	return linkNIC, nil
}

// DeleteLinkNIC removes a LinkNIC from the netstack (design §5.6).
// Called by MeshManager when P2P layer disconnects a link.
func (n *Netstack) DeleteLinkNIC(linkNIC *LinkNIC) error {
	if linkNIC == nil {
		return nil
	}
	if n.ns == nil {
		return fmt.Errorf("netstack not initialized")
	}

	// Remove from netstack
	if err := n.ns.RemoveNIC(linkNIC.nicID); err != nil {
		return fmt.Errorf("failed to remove NIC %d: %v", linkNIC.nicID, err)
	}

	util.LogModuleInfo("netstack", "[NETSTACK] removed Link NIC %d for peer %s", linkNIC.nicID, linkNIC.peerNodeID)
	return nil
}

// UpdateLinkRoutes clears the gVisor route table to honor design §1.2:
// the static route table is empty by design — every routing decision
// is driven by RouteSelector (branches 1-4 per §2.3). Conntrack-managed
// return traffic is handled by FindRouteViaNIC and skips the table
// entirely (patch #6).
//
// This function remains the single writer of the table; future hooks that
// want to add a route should be evaluated against §1.2 first.
func (n *Netstack) UpdateLinkRoutes() error {
	if n.ns == nil {
		return fmt.Errorf("netstack not initialized")
	}
	n.ns.SetRouteTable(nil)
	util.LogModuleInfo("netstack", "[NETSTACK] route table cleared (per design §1.2; all routing by RouteSelector)")
	return nil
}

// Addr returns the host IP address (TUN adapter OS side, .2).
func (n *Netstack) Addr() tcpip.Address {
	return n.addr
}

// DNSAddr returns the GIP address (netstack DNS, .3).
func (n *Netstack) DNSAddr() tcpip.Address {
	return n.dnsAddr
}

// CloseCh returns the close channel for stack goroutine cancellation.
func (n *Netstack) CloseCh() <-chan struct{} {
	return n.closeCh
}

// WaitGroup returns the wait group for stack goroutines.
func (n *Netstack) WaitGroup() *sync.WaitGroup {
	return &n.wg
}

// IsRunning reports whether the netstack is running.
func (n *Netstack) IsRunning() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.running
}

// SetMeshSubnet sets the mesh subnet for writeLoop routing decisions.
func (n *Netstack) SetMeshSubnet(subnet *net.IPNet) {
	n.meshSubnet = subnet
}

// SetLocalMeshVIPFunc sets the function to check if an IP is a local mesh VIP.
func (n *Netstack) SetLocalMeshVIPFunc(f func(ip net.IP) bool) {
	n.isLocalMeshVIP = f
}

// SetLookupDomainFunc sets the function to look up domain name from FakeIP.
func (n *Netstack) SetLookupDomainFunc(f func(ip string) string) {
	n.lookupDomainFunc = f
}

// SetCallbacks sets the forwarder callbacks.
func (n *Netstack) SetCallbacks(cb *ForwarderCallbacks) {
	n.callbacks = cb
}

// SetTUNSrcTable installs the pre-SNAT source table used to resolve display
// source addresses for TUN-entered connections.
func (n *Netstack) SetTUNSrcTable(t *TUNSrcTable) {
	n.tunSrcTable = t
}

// resolveOriginalSrc resolves the display source IP for an accepted flow.
// Priority: explicit callback (if installed), then the TUN source table.
// Returns the original IP and whether a rewrite was found; on a miss the
// caller keeps the SNAT'd address (the VIP).
func (n *Netstack) resolveOriginalSrc(proto int, srcIP net.IP, dstIP net.IP, dstPort uint16, srcPort uint16) net.IP {
	if n.callbacks != nil && n.callbacks.ResolveOriginalSrc != nil {
		if orig, ok := n.callbacks.ResolveOriginalSrc(proto, srcIP, dstIP, dstPort, srcPort); ok {
			return orig
		}
		return srcIP
	}
	if n.tunSrcTable != nil {
		if orig := n.tunSrcTable.Lookup(byte(proto), dstIP, dstPort, srcPort); orig != nil {
			return orig
		}
	}
	return srcIP
}

// selectRouteFunc builds the SelectRoute decision callback backing
// RouteSelector branches 2 (mesh, direct LinkNIC) and 3 (non-mesh advertised,
// IPIP to egress EIP). Extracted from SetMeshManager so the identical
// decision can be stored on n.selectRoute and re-run by MeshEgressNode.
func (n *Netstack) selectRouteFunc(meshMgr *MeshManager) SelectRouteFunc {
	return func(src, dst net.IP) (SelectRouteResult, bool) {
		// D17: read the immutable route table in place — no per-packet copy.
		routes := meshMgr.RouteTableRoutes()
		if routes == nil {
			util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s routeTable=nil", dst)
			return SelectRouteResult{}, false
		}

		// Diagnostic: log route table contents for debugging.
		// Guarded: building the prefixes slice String()ifies every
		// prefix — keep that cost off the hot path (audit item 10).
		if util.GetModuleLogLevel("route") <= util.LogLevelDebug {
			prefixes := make([]string, 0, len(routes))
			for _, route := range routes {
				prefixes = append(prefixes, route.Prefix.String())
			}
			util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s routeCount=%d prefixes=%v", dst, len(routes), prefixes)
		}

		for _, route := range routes {
			if !route.Prefix.Contains(dst) {
				continue
			}
			// Diagnostic: log matching prefix
			util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s match prefix=%s entries=%d", dst, route.Prefix, len(route.Entries))
			if len(route.Entries) == 0 {
				continue
			}

			localNodeID := meshMgr.GetNodeID()

			// Branch 2: mesh prefix. The route is classified by ownership at
			// table-build time (an assigned node subnet), not by containment in
			// a configured pool: node subnets may be planned arbitrarily.
			if route.Kind == RouteKindMeshSubnet {
				targetNodeID := meshMgr.SelectMeshOwner(route.Entries)
				if targetNodeID == "" {
					util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s prefix=%s no_mesh_owner", dst, route.Prefix)
					continue
				}
				if targetNodeID == localNodeID {
					util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s branch=local_mesh prefix=%s target=%s (local node)", dst, route.Prefix, targetNodeID)
					return SelectRouteResult{LocalStack: true, TargetNodeID: targetNodeID}, true
				}
				nextHopID, linkNIC, pathMTU := meshMgr.nextHopLinkBudget(targetNodeID)
				if nextHopID == "" || linkNIC == nil || linkNIC.nicID == 0 {
					util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s prefix=%s target=%s no_nexthop_link", dst, route.Prefix, targetNodeID)
					continue
				}
				util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s branch=mesh prefix=%s target=%s nextHop=%s linkNIC=%d pathMTU=%d", dst, route.Prefix, targetNodeID, nextHopID, linkNIC.nicID, pathMTU)
				if meshMgr.E2EEnabled() {
					// Unified envelope: branch 2 also rides the E2E delivery
					// header to the owner, indistinguishable from branch 3.
					// EXCEPTION: the delivery header's own route to the owner
					// EIP must stay direct. Re-encapsulating it would recurse
					// (outer dst -> branch 2 -> IPIP -> outer dst ...).
					if eip := meshMgr.GetEIPForNode(targetNodeID); eip != nil {
						if dst.Equal(eip) {
							return SelectRouteResult{LinkNIC: linkNIC.nicID, TargetNodeID: targetNodeID, LegMTU: pathMTU}, true
						}
						return SelectRouteResult{
							LinkNIC:      linkNIC.nicID,
							EgressEIP:    eip,
							NeedIPIP:     true,
							TargetNodeID: targetNodeID,
							LegMTU:       pathMTU,
							InnerMTU:     e2eInnerBudget(pathMTU),
						}, true
					}
				}
				return SelectRouteResult{LinkNIC: linkNIC.nicID, TargetNodeID: targetNodeID, LegMTU: pathMTU}, true
			}

			// Branch 3: non-mesh advertised prefix → IPIP to egress EIP over
			// next-hop Link NIC. Only this branch elects among several owners,
			// and only here does the client source take part.
			targetNodeID := meshMgr.SelectEgressNodeID(src, route.Prefix.String(), route.Entries)
			if targetNodeID == "" {
				util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s prefix=%s no_egress_node", dst, route.Prefix)
				continue
			}
			util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s src=%v prefix=%s targetNode=%s", dst, src, route.Prefix, targetNodeID)
			if targetNodeID == localNodeID {
				// Local delivery: this node owns the advertised prefix.
				util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s branch=local_advertised prefix=%s target=%s (local node)", dst, route.Prefix, targetNodeID)
				return SelectRouteResult{LocalStack: true, TargetNodeID: targetNodeID}, true
			}

			// The frame-level decap at the peer matches on outer dst == its
			// local EIP (design §2.4). Use Dijkstra result directly (LinkNIC).
			nextHopID, linkNIC, pathMTU := meshMgr.nextHopLinkBudget(targetNodeID)
			if nextHopID == "" || linkNIC == nil || linkNIC.nicID == 0 {
				util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s prefix=%s target=%s no_nexthop_link_ipip", dst, route.Prefix, targetNodeID)
				continue
			}
			targetEIP := meshMgr.GetEIPForNode(targetNodeID)
			if targetEIP == nil {
				util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s prefix=%s target=%s no_eip", dst, route.Prefix, targetNodeID)
				continue
			}
			util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s branch=ipip prefix=%s target=%s nextHop=%s linkNIC=%d egressEIP=%s pathMTU=%d", dst, route.Prefix, targetNodeID, nextHopID, linkNIC.nicID, targetEIP, pathMTU)
			res := SelectRouteResult{
				LinkNIC:      linkNIC.nicID,
				EgressEIP:    targetEIP,
				NeedIPIP:     true,
				TargetNodeID: targetNodeID,
				LegMTU:       pathMTU,
			}
			if meshMgr.E2EEnabled() {
				res.InnerMTU = e2eInnerBudget(pathMTU)
			}
			return res, true
		}
		util.LogModuleDebug("route", "[SELECT-ROUTE] dst=%s no_match", dst)
		return SelectRouteResult{}, false
	}
}

// IsMeshUnreachable reports whether dst belongs to a node's assigned mesh
// subnet but has no usable route right now (link down or topology not
// converged, D27). Local subnet addresses (VIP/GIP/hostIP/fakeIP) are never
// considered unreachable.
func (n *Netstack) IsMeshUnreachable(dst net.IP) bool {
	if dst == nil || n.meshMgr == nil || !n.meshMgr.IsMeshSubnetAddress(dst) {
		return false
	}
	if n.meshSubnet != nil && n.meshSubnet.Contains(dst) {
		return false
	}
	if n.selectRoute == nil {
		return false
	}
	_, ok := n.selectRoute(nil, dst)
	return !ok
}

// MeshEgressNode returns the node ID the mesh routing decision would egress
// through for (src, dst), or "" when dst is local / not routed via mesh. src
// is the real client source so the display label matches the source-aware
// IPIP election; pass nil when unknown. Re-runs the stored SelectRoute
// decision; display-only, so a TOCTOU race with live routing changes only
// affects the logged "via" label.
func (n *Netstack) MeshEgressNode(src, dst net.IP) string {
	if n.selectRoute == nil {
		return ""
	}
	r, ok := n.selectRoute(src, dst)
	if !ok || r.LocalStack {
		return ""
	}
	return r.TargetNodeID
}

// SetDNSHijacker sets the DNS hijacker and FakeIP pool.
func (n *Netstack) SetDNSHijacker(h *DNSHijacker, fakeIP *FakeIPPool) {
	n.dnsHijacker = h
	n.fakeIPPool = fakeIP
}

// BindNetstack binds the netstack to the DNS hijacker.
func (n *Netstack) BindNetstack() error {
	if n.dnsHijacker == nil {
		return fmt.Errorf("DNS hijacker not set")
	}
	if !n.IsRunning() {
		return fmt.Errorf("netstack not running")
	}
	n.dnsHijacker.BindNetstack(n.Stack(), n.Addr(), n.DNSAddr())
	return nil
}

// StartDNSHijacker starts the DNS hijacker.
func (n *Netstack) StartDNSHijacker() error {
	if n.dnsHijacker == nil {
		return fmt.Errorf("DNS hijacker not set")
	}
	if err := n.dnsHijacker.Start(n.WaitGroup()); err != nil {
		return fmt.Errorf("start DNS hijacker: %w", err)
	}
	if n.fakeIPPool != nil {
		n.fakeIPPool.SetOnChange(n.notifyStatsChanged)
	}
	return nil
}

// notifyStatsChanged debounces stats notifications to avoid excessive API calls.
func (n *Netstack) notifyStatsChanged() {
	n.statsNotifyMu.Lock()
	defer n.statsNotifyMu.Unlock()

	if n.statsNotifyTimer != nil {
		return // already scheduled
	}

	// Use 2-second debounce to avoid excessive API calls from rapidly changing counters
	n.statsNotifyTimer = time.AfterFunc(2*time.Second, func() {
		n.statsNotifyMu.Lock()
		n.statsNotifyTimer = nil
		n.statsNotifyMu.Unlock()

		// Call the stats notify callback if set
		if n.callbacks != nil && n.callbacks.StatsNotify != nil {
			n.callbacks.StatsNotify()
		}
	})
}

// GetDNSHijacker returns the DNS hijacker.
func (n *Netstack) GetDNSHijacker() *DNSHijacker {
	return n.dnsHijacker
}

// GetFakeIPPool returns the FakeIP pool.
func (n *Netstack) GetFakeIPPool() *FakeIPPool {
	return n.fakeIPPool
}

// SetDNSDomainResolver sets the domain resolver callback for mesh DNS resolution.
func (n *Netstack) SetDNSDomainResolver(resolver func(src net.IP, domain string) (*net.IPNet, bool)) {
	if n.dnsHijacker != nil {
		n.dnsHijacker.SetDomainResolver(resolver)
	}
}

// SetModeBTable sets the Mode B connection tracking table.
func (n *Netstack) SetModeBTable(t *ModeBTable) {
	n.modeBTable = t
}

// GetModeBTable returns the Mode B connection tracking table.
func (n *Netstack) GetModeBTable() *ModeBTable {
	return n.modeBTable
}

// SetPreConnectCallback sets the callback for Mode B registration before connect.
func (n *Netstack) SetPreConnectCallback(callback func(dstAddr tcpip.Address, dstPort, srcPort uint16)) {
	n.preConnectCallback = callback
}

// SetLocalMeshNodeID sets the local mesh node ID for nodeID.phn → 127.0.0.1 resolution.
func (n *Netstack) SetLocalMeshNodeID(nodeID string) {
	n.localMeshNodeID = nodeID
}

// SetMeshConfig sets the mesh VIP configuration.
func (n *Netstack) SetMeshConfig(localVIPs []net.IP) {
	n.localMeshVIPs = make(map[string]bool)
	for _, vip := range localVIPs {
		n.localMeshVIPs[vip.String()] = true
	}
}

// SetTCPKeepalive sets the TCP keepalive settings.
func (n *Netstack) SetTCPKeepalive(ka *config.MeshTCPKeepalive) {
	n.tcpKeepalive = ka
}

// applyTCPKeepalive applies TCP keepalive settings to an endpoint.
func (n *Netstack) applyTCPKeepalive(ep tcpip.Endpoint) {
	kaIdle := n.tcpKeepalive.GetIdle()
	kaInterval := n.tcpKeepalive.GetInterval()
	kaCount := n.tcpKeepalive.GetCount()
	ep.SocketOptions().SetKeepAlive(true)
	idle := tcpip.KeepaliveIdleOption(time.Duration(kaIdle) * time.Second)
	if err := ep.SetSockOpt(&idle); err != nil {
		util.LogModuleDebug("netstack", "[TCP] failed to set keepalive idle: %v", err)
	}
	interval := tcpip.KeepaliveIntervalOption(time.Duration(kaInterval) * time.Second)
	if err := ep.SetSockOpt(&interval); err != nil {
		util.LogModuleDebug("netstack", "[TCP] failed to set keepalive interval: %v", err)
	}
	count := tcpip.SockOptInt(kaCount)
	if err := ep.SetSockOptInt(tcpip.KeepaliveCountOption, int(count)); err != nil {
		util.LogModuleDebug("netstack", "[TCP] failed to set keepalive count: %v", err)
	}
}

// ConfigureMeshAddresses computes and stores the mesh-derived addresses.
// VIP (.1) = mesh routing + NAT source, hostIP (.2) = TUN adapter, GIP (.3) = netstack/DNS.
func (n *Netstack) ConfigureMeshAddresses(subnet *net.IPNet) error {
	if subnet == nil {
		return nil
	}
	ip4 := subnet.IP.To4()
	if ip4 == nil {
		return fmt.Errorf("mesh subnet must be IPv4")
	}

	// .1 = VIP (used for NAT source, registered in mesh module)
	// .2 = hostIP (TUN adapter OS side)
	// .3 = GIP (netstack internal, DNS, proxy socket source)
	hostIP := net.IP{ip4[0], ip4[1], ip4[2], ip4[3] + 2}
	gip := net.IP{ip4[0], ip4[1], ip4[2], ip4[3] + 3}

	n.addr = tcpip.AddrFrom4Slice(hostIP)
	n.dnsAddr = tcpip.AddrFrom4Slice(gip)
	n.addrSet = true

	util.LogModuleDebug("netstack", "netstack: mesh addresses: hostIP=%s GIP=%s", hostIP, gip)
	return nil
}

// AddrSet reports whether mesh addresses have been configured.
func (n *Netstack) AddrSet() bool {
	return n.addrSet
}

// Start initializes the gVisor netstack and starts all stack goroutines.
func (n *Netstack) Start() error {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.running {
		return fmt.Errorf("netstack already running")
	}

	if !n.addrSet {
		return fmt.Errorf("netstack: addresses not configured (ConfigureMeshAddresses must be called before Start)")
	}

	// Initialize the gVisor stack
	if err := n.initStack(); err != nil {
		return fmt.Errorf("netstack: init: %w", err)
	}

	// Start stack-level goroutines
	n.running = true
	n.closeCh = make(chan struct{})

	n.wg.Add(3)
	go n.acceptTCP()
	go n.acceptUDP()
	go n.writeLoop()

	// Diagnostic goroutine
	n.wg.Add(1)
	go n.logPacketCounts()

	util.LogModuleDebug("netstack", "netstack: started")
	return nil
}

// Stop stops the gVisor netstack and waits for all goroutines to finish.
func (n *Netstack) Stop() error {
	n.mu.Lock()
	if !n.running {
		n.mu.Unlock()
		return nil
	}
	n.running = false
	close(n.closeCh)
	n.mu.Unlock()

	// The DNS hijacker registers its goroutines (dnsWorkerLoop pool, serveLoop,
	// forwarderListener) on this same WaitGroup via WaitGroup() in Start, but
	// they wait on the hijacker's own close/stop channels. Signal it first or
	// wg.Wait blocks forever.
	if n.dnsHijacker != nil {
		n.dnsHijacker.Stop()
	}

	// Wait for stack goroutines to finish
	n.wg.Wait()

	if n.ns != nil {
		n.ns.Close()
	}

	util.LogModuleDebug("netstack", "netstack: stopped")
	return nil
}

// initStack creates the gvisor netstack per design §1.1:
// NIC 1: TUN adapter (channel.Endpoint) - VIP(.1)/GIP(.3) bound, promiscuous,
//
//	forwarding enabled. TUN device I/O + local mesh service addresses.
//
// NIC 2+: per-peer Link NICs (created by P2P layer via CreateLinkNIC).
// IPIP encapsulation happens in the forwarding path; decapsulation at the
// frame layer (HandleMeshFrame). There is no shared mesh NIC (meshEP retired).
// InnerMTU is the inner-packet MTU of the mesh overlay. It is the single
// source of truth for the TUN adapter MTU (tun.OverlayMTU) and the IPIP route
// MTU, so the stack derives MSS and fragments oversize packets natively.
const InnerMTU = 1400

// legWireOverhead is the worst-case overhead between an inner IP packet and
// the underlay path: frame 3B + AEAD 40B + outer IP/UDP 28B + IPIP 20B. The
// IPIP term is included unconditionally so a path that mixes mesh and IPIP
// traffic never under-budgets.
const legWireOverhead = 91

// InnerBudgetForPath converts an underlay path MTU into the overlay inner
// packet budget. Undeclared (0) or wide (>=1492) paths keep InnerMTU, so their
// behaviour is bit-identical to today.
func InnerBudgetForPath(m uint16) uint32 {
	if m == 0 || m >= 1492 {
		return InnerMTU
	}
	b := int(m) - legWireOverhead
	if b < 576 {
		b = 576
	}
	return uint32(b)
}

func (n *Netstack) initStack() error {
	// NIC 1: TUN adapter (channel endpoint). Its link MTU MUST equal the TUN
	// adapter MTU (InnerMTU, mirrored by tun.OverlayMTU): routes through NIC 1
	// (mode-B/bypass-gateway return paths) fall back to this link MTU when no
	// per-route MTU is set, so a larger value would derive an oversized MSS and
	// emit packets the OS TUN (MTU 1400) silently drops. IPIP outer header
	// headroom is irrelevant here — encapsulated traffic egresses via the Link
	// NICs (NIC 2+), never this TUN-side endpoint.
	linkEP := channel.New(8192, InnerMTU, "")
	n.linkEP = linkEP

	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
		// HandleLocal: REMOVED (2026-10-08) — single-variable regression test.
		// With HandleLocal=true, external DNS queries (198.51.100.7 -> 100.0.0.3:53)
		// are dropped before reaching the DNS hijacker. Verified at commit f1a2a87
		// on QG: 100% of nslookup timeouts despite correct stack/route setup.
		// Root cause investigation: see gvisor-fork pkg/tcpip/network/ipv4/ipv4.go
		// HandlePacket's "if e.protocol.stack.HandleLocal()" branch — under
		// NIC1 promiscuous+forwarding it drops packets whose SOURCE is one of
		// our own addresses; combined with the Input-chain SNAT that rewrites
		// the source to VIP before local delivery, the return-path SNAT/conntrack
		// loop no longer matches, so the DNS reply is silently discarded.
	})
	n.ns = s

	// TCP tuning: raise the buffer range ceiling (the advertised window is
	// hardcoded to buffer/2, so Max 4MB caps a single stream at ~2MB window)
	// and switch congestion control from Reno to CUBIC. All stack-level; no
	// fork changes. Must run before the forwarder is registered (:1817) so
	// accepted endpoints inherit these. Reference: Tailscale #21651 measured
	// netstack Reno 22Mbps vs CUBIC 68Mbps at ~60ms RTT.
	s.SetTransportProtocolOption(tcp.ProtocolNumber, &tcpip.TCPSendBufferSizeRangeOption{
		Min: 4096, Default: 1 << 20, Max: 16 << 20})
	s.SetTransportProtocolOption(tcp.ProtocolNumber, &tcpip.TCPReceiveBufferSizeRangeOption{
		Min: 4096, Default: 1 << 20, Max: 16 << 20})
	cc := tcpip.CongestionControlOption("cubic")
	s.SetTransportProtocolOption(tcp.ProtocolNumber, &cc)

	// Optional inner-TCP RTO floor. The carrier TCP's own RTO is ~223ms on the
	// lossy WAN; with the default 200ms inner MinRTO, an outer retransmission
	// can trigger a spurious inner RTO on each carrier loss event, which then
	// backs off and stalls the inner flow for seconds. A floor above the
	// carrier RTO (e.g. 500ms) decouples the two. Inert unless the env is set.
	if v := os.Getenv("PHAETHON_INNER_MIN_RTO_MS"); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			opt := tcpip.TCPMinRTOOption(time.Duration(ms) * time.Millisecond)
			s.SetTransportProtocolOption(tcp.ProtocolNumber, &opt)
			util.LogModuleInfo("netstack", "[NETSTACK] inner TCP MinRTO=%dms", ms)
		}
	}

	// Optional inner-TCP RTO backoff cap (fork patch). When a mesh carrier is a
	// UDP leg or a lossy/HOL-blocked TCP leg, a lost inner segment is recovered
	// only by the inner RTO. RFC 6298 doubles it on every timeout (up to 2^6..2^7
	// x RTO), turning one loss into a 10-30s stall even after the carrier has
	// recovered. The cap bounds the retransmission interval without changing
	// the connection give-up ceiling (`TCPMaxRTOOption` semantics). Inert unless
	// the env is set.
	if v := os.Getenv("PHAETHON_INNER_MAX_RTO_MS"); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			opt := tcpip.TCPRTOBackoffCapOption(time.Duration(ms) * time.Millisecond)
			if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &opt); err != nil {
				util.LogModuleWarn("netstack", "[NETSTACK] inner TCP RTO backoff cap=%dms rejected: %v", ms, err)
			} else {
				util.LogModuleInfo("netstack", "[NETSTACK] inner TCP RTO backoff cap=%dms", ms)
			}
		}
	}

	if err := s.CreateNIC(1, linkEP); err != nil {
		return fmt.Errorf("create nic 1: %v", err)
	}

	// NIC 1: TUN adapter
	// Promiscuous=true: accept all inbound packets (fakeIP, raw-IP, transit)
	// Spoofing=true: allow packets with external source IPs from Forwarder
	// Forwarding=true: stack forwards packets (required for NAT + IPIP egress)
	s.SetPromiscuousMode(1, true)
	_ = s.SetSpoofing(1, true)
	_ = s.SetForwardingDefaultAndAllNICs(ipv4.ProtocolNumber, true)
	_ = s.SetForwardingDefaultAndAllNICs(ipv6.ProtocolNumber, true)
	s.SetNICName(1, "tun")

	// Bind GIP (.3) to NIC 1: admin/DNS listen address (design §1.1)
	if n.dnsAddr != (tcpip.Address{}) {
		gipAddr := tcpip.AddressWithPrefix{Address: n.dnsAddr, PrefixLen: 32}
		if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
			Protocol:          ipv4.ProtocolNumber,
			AddressWithPrefix: gipAddr,
		}, stack.AddressProperties{}); err != nil {
			return fmt.Errorf("add GIP address to NIC 1: %v", err)
		}
	}

	// DIAG-DEBUG: log runtime HandleLocal value (used to gate stack-internal
	// loopback for self-addressed packets — see ResolveDomain DNS path).
	util.LogModuleInfo("netstack", "[DIAG-DEBUG] initStack: HandleLocal=%v (gVisor stack.New option, controls self-addressed packet loopback)", s.HandleLocal())

	// VIP is NOT bound to any NIC: it is only a NAT/SNAT identity.
	// EIP is NOT bound anywhere: it is a tunnel identity used as the IPIP
	// outer source; decapsulation happens at the frame layer (HandleMeshFrame).

	// Route table cleared (design §1.2). All routing decisions are
	// driven by the RouteSelector (set up in SetMeshManager).
	if err := n.UpdateLinkRoutes(); err != nil {
		return fmt.Errorf("clear routes: %v", err)
	}

	// Configure iptables SNAT for bypass gateway (design §8.4)
	// Packets from TUN (NIC 1) going to external networks need SNAT: src → VIP
	// conntrack automatically handles reverse NAT (DNAT) for return packets
	// Patch #4 enables InputInterface matching in Postrouting hook.
	// NOTE: the filter matches the receiving NIC NAME (pkt.InputNICName =
	// FindNICNameFromID(pkt.NICID)), and NIC 1 is named "tun".
	if n.meshSubnet != nil {
		// Calculate VIP (subnet + 1)
		vipIP := make(net.IP, 4)
		copy(vipIP, n.meshSubnet.IP.To4())
		vipIP[3] = vipIP[3] + 1
		vipAddr := tcpip.AddrFrom4Slice(vipIP)

		// Create NAT table mirroring upstream DefaultTables structure: every
		// hook the NAT table traverses (Prerouting/Input/Output/Postrouting)
		// MUST have a real chain — CheckPrerouting etc. index
		// BuiltinChains[hook] unconditionally, so HookUnset there panics
		// (Rules[-1]). Only Forward may be HookUnset (never traversed by NAT).
		//
		// Rule: packets that entered via NIC 1 (TUN adapter) and are being
		// forwarded get SNAT src → VIP (bypass gateway). Packets entering via
		// Link NICs or generated locally (InputNICName="" for stack sockets)
		// fall through to the catch-all accept, untouched.
		natTable := stack.Table{
			Rules: []stack.Rule{
				// Prerouting chain: accept all.
				{Filter: stack.EmptyFilter4(), Target: &stack.AcceptTarget{NetworkProtocol: ipv4.ProtocolNumber}},
				// Input chain: SNAT TUN-entered locally-delivered traffic to VIP.
				// This ensures local services (DNSHijacker, Forwarder) see src=VIP,
				// so their replies can be DNAT'd back by conntrack.
				{
					Filter: stack.IPHeaderFilter{
						InputInterface:       "tun",
						InputInterfaceInvert: false,
					},
					Target: &stack.SNATTarget{
						Addr:            vipAddr,
						NetworkProtocol: ipv4.ProtocolNumber,
						ChangeAddress:   true,
					},
				},
				// Input catch-all: non-TUN traffic passes unchanged.
				{Filter: stack.EmptyFilter4(), Target: &stack.AcceptTarget{NetworkProtocol: ipv4.ProtocolNumber}},
				// Output chain: accept all.
				{Filter: stack.EmptyFilter4(), Target: &stack.AcceptTarget{NetworkProtocol: ipv4.ProtocolNumber}},
				// Postrouting chain: SNAT TUN-entered forwarded traffic to VIP.
				// Filter matches the receiving NIC NAME (pkt.InputNICName =
				// FindNICNameFromID(pkt.NICID), set by handleValidatedPacket
				// to the receiving NIC); NIC 1 is named "tun".
				{
					Filter: stack.IPHeaderFilter{
						InputInterface:       "tun",
						InputInterfaceInvert: false,
					},
					Target: &stack.SNATTarget{
						Addr:            vipAddr,
						NetworkProtocol: ipv4.ProtocolNumber,
						ChangeAddress:   true,
					},
				},
				// Postrouting catch-all: mesh/local traffic passes unchanged.
				{Filter: stack.EmptyFilter4(), Target: &stack.AcceptTarget{NetworkProtocol: ipv4.ProtocolNumber}},
			},
			BuiltinChains: [stack.NumHooks]int{
				stack.Prerouting:  0,
				stack.Input:       1, // Entry point to the Input chain
				stack.Forward:     stack.HookUnset,
				stack.Output:      3,
				stack.Postrouting: 4, // Entry point to the Postrouting chain
			},
			Underflows: [stack.NumHooks]int{
				stack.Prerouting:  0,
				stack.Input:       3, // After Input SNAT rule, before catch-all
				stack.Forward:     stack.HookUnset,
				stack.Output:      3,
				stack.Postrouting: 6, // After Postrouting SNAT rule
			},
		}

		// Replace NAT table (ipv4=false means IPv4)
		s.IPTables().ReplaceTable(stack.NATID, natTable, false /* ipv6 */)
		util.LogModuleInfo("netstack", "netstack: iptables SNAT configured (VIP=%s, Postrouting InputInterface=tun)", vipAddr)
	}

	util.LogModuleInfo("netstack", "netstack: initialized (NIC 1: TUN, GIP=%s; Link NICs created by P2P layer)", n.dnsAddr)
	return nil
}

// InjectInbound injects a raw IP packet into the netstack via the link endpoint.
// Used by the TUN engine's meshOutboundLoop for packet re-injection.
func (n *Netstack) InjectInbound(proto tcpip.NetworkProtocolNumber, data []byte) {
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
		Payload: buffer.MakeWithData(data),
	})
	defer pkt.DecRef()
	n.linkEP.InjectInbound(proto, pkt)
}

// IsMeshIP checks if an IP belongs to a node's assigned mesh subnet (LSDB
// ownership), not the configured network pool.
func (n *Netstack) IsMeshIP(ip net.IP) bool {
	if n.isMeshIPFunc != nil {
		return n.isMeshIPFunc(ip)
	}
	return false
}

// IsLocalMeshVIP checks if an IP is a local mesh VIP.
func (n *Netstack) IsLocalMeshVIP(ip net.IP) bool {
	if n.isLocalMeshVIP != nil {
		return n.isLocalMeshVIP(ip)
	}
	return false
}

// NetDial dials a connection through the netstack.
func (n *Netstack) NetDial(network, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	return n.NetDialContext(ctx, network, addr)
}

// NetDialContext is NetDial with caller-provided cancellation/deadline.
// TCP connect aborts promptly on ctx cancellation (dialTCP closes the endpoint
// and the pending SYN); the caller owns the timeout budget.
func (n *Netstack) NetDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	util.LogModuleDebug("netstack", "netstack: NetDial called with network=%s addr=%s", network, addr)
	n.mu.Lock()
	running := n.running
	ns := n.ns
	n.mu.Unlock()

	if !running || ns == nil {
		return nil, fmt.Errorf("netstack not running")
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("netstack dial: parse addr: %w", err)
	}
	portNum, err := net.LookupPort(network, port)
	if err != nil {
		return nil, fmt.Errorf("netstack dial: parse port: %w", err)
	}

	ip := net.ParseIP(host)
	if ip == nil {
		return nil, fmt.Errorf("netstack dial: not an IP: %s", host)
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("netstack dial: IPv6 not supported: %s", host)
	}

	var arr [4]byte
	copy(arr[:], ip4)
	remoteAddr := tcpip.FullAddress{
		Addr: tcpip.AddrFrom4(arr),
		Port: uint16(portNum),
	}

	switch network {
	case "tcp", "tcp4":
		util.LogModuleDebug("netstack", "netstack: DialContextTCP to %s:%d", host, portNum)
		conn, err := n.dialTCP(ctx, ns, remoteAddr)
		if err != nil {
			util.LogModuleWarn("netstack", "netstack: DialContextTCP failed: %v", err)
			return nil, err
		}
		util.LogModuleDebug("netstack", "netstack: DialContextTCP succeeded to %s:%d", host, portNum)
		return conn, nil
	case "udp", "udp4":
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return gonet.DialUDP(ns, nil, &remoteAddr, ipv4.ProtocolNumber)
	default:
		return nil, fmt.Errorf("netstack dial: unsupported network: %s", network)
	}
}

// dialTCP creates a TCP connection through the netstack.
func (n *Netstack) dialTCP(ctx context.Context, s *stack.Stack, remoteAddr tcpip.FullAddress) (net.Conn, error) {
	var wq waiter.Queue
	ep, tcpErr := s.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if tcpErr != nil {
		return nil, fmt.Errorf("create endpoint: %s", tcpErr)
	}

	// Bind to GIP (dnsAddr) with port 0 to allocate a source port
	localAddr := tcpip.FullAddress{
		Addr: n.dnsAddr,
		Port: 0,
	}
	if tcpErr := ep.Bind(localAddr); tcpErr != nil {
		ep.Close()
		return nil, fmt.Errorf("bind: %s", tcpErr)
	}

	// Create wait queue entry for connect completion
	waitEntry, notifyCh := waiter.NewChannelEntry(waiter.WritableEvents)
	wq.EventRegister(&waitEntry)
	defer wq.EventUnregister(&waitEntry)

	select {
	case <-ctx.Done():
		ep.Close()
		return nil, ctx.Err()
	default:
	}

	// Now connect (sends SYN)
	tcpErr = ep.Connect(remoteAddr)
	if _, ok := tcpErr.(*tcpip.ErrConnectStarted); ok {
		select {
		case <-ctx.Done():
			ep.Close()
			return nil, ctx.Err()
		case <-notifyCh:
		}
		tcpErr = ep.LastError()
	}
	if tcpErr != nil {
		ep.Close()
		return nil, &net.OpError{
			Op:   "connect",
			Net:  "tcp",
			Addr: fullToTCPAddr(remoteAddr),
			Err:  fmt.Errorf("%s", tcpErr),
		}
	}

	// DIAG-DEBUG: log the actual src/dst assigned by gVisor for outbound TCP.
	if la, lerr := ep.GetLocalAddress(); lerr == nil {
		if ra, rerr := ep.GetRemoteAddress(); rerr == nil {
			util.LogModuleInfo("netstack", "[DIAG-DEBUG] dialTCP src=%s:%d dst=%s:%d HandleLocal=%v",
				la.Addr, la.Port, ra.Addr, ra.Port, s.HandleLocal())
		}
	}

	n.applyTCPKeepalive(ep)
	return gonet.NewTCPConn(&wq, ep), nil
}

// NetDialWithPreConnect dials through the netstack with a pre-connect callback.
// The callback is called after bind (port allocated) but before connect (SYN sent),
// allowing ModeBTable registration before the forwarder is triggered.
func (n *Netstack) NetDialWithPreConnect(network, addr string, preConnect func(dstAddr tcpip.Address, dstPort, srcPort uint16)) (net.Conn, error) {
	n.mu.Lock()
	running := n.running
	ns := n.ns
	n.mu.Unlock()

	if !running || ns == nil {
		return nil, fmt.Errorf("netstack not running")
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("netstack dial: parse addr: %w", err)
	}
	portNum, err := net.LookupPort(network, port)
	if err != nil {
		return nil, fmt.Errorf("netstack dial: parse port: %w", err)
	}

	ip := net.ParseIP(host)
	if ip == nil {
		return nil, fmt.Errorf("netstack dial: not an IP: %s", host)
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("netstack dial: IPv6 not supported: %s", host)
	}

	var arr [4]byte
	copy(arr[:], ip4)
	remoteAddr := tcpip.FullAddress{
		Addr: tcpip.AddrFrom4(arr),
		Port: uint16(portNum),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	if network != "tcp" && network != "tcp4" {
		return nil, fmt.Errorf("netstack dial: unsupported network: %s", network)
	}

	var wq waiter.Queue
	ep, tcpErr := ns.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if tcpErr != nil {
		return nil, fmt.Errorf("create endpoint: %s", tcpErr)
	}

	// Bind to GIP (dnsAddr) with port 0 to allocate a source port
	localAddr := tcpip.FullAddress{
		Addr: n.dnsAddr,
		Port: 0,
	}
	if tcpErr := ep.Bind(localAddr); tcpErr != nil {
		ep.Close()
		return nil, fmt.Errorf("bind: %s", tcpErr)
	}

	// Get the allocated source port
	localAddr, tcpErr = ep.GetLocalAddress()
	if tcpErr != nil {
		ep.Close()
		return nil, fmt.Errorf("get local address: %s", tcpErr)
	}
	srcPort := localAddr.Port

	// Call pre-connect callback if set (for ModeBTable registration)
	if preConnect != nil {
		preConnect(remoteAddr.Addr, remoteAddr.Port, srcPort)
	}

	// Create wait queue entry for connect completion
	waitEntry, notifyCh := waiter.NewChannelEntry(waiter.WritableEvents)
	wq.EventRegister(&waitEntry)
	defer wq.EventUnregister(&waitEntry)

	select {
	case <-ctx.Done():
		ep.Close()
		return nil, ctx.Err()
	default:
	}

	// Now connect (sends SYN)
	tcpErr = ep.Connect(remoteAddr)
	if _, ok := tcpErr.(*tcpip.ErrConnectStarted); ok {
		select {
		case <-ctx.Done():
			ep.Close()
			return nil, ctx.Err()
		case <-notifyCh:
		}
		tcpErr = ep.LastError()
	}
	if tcpErr != nil {
		ep.Close()
		return nil, &net.OpError{
			Op:   "connect",
			Net:  "tcp",
			Addr: fullToTCPAddr(remoteAddr),
			Err:  fmt.Errorf("%s", tcpErr),
		}
	}

	// DIAG-DEBUG: log the actual src/dst assigned by gVisor for outbound TCP.
	if la, lerr := ep.GetLocalAddress(); lerr == nil {
		if ra, rerr := ep.GetRemoteAddress(); rerr == nil {
			util.LogModuleInfo("netstack", "[DIAG-DEBUG] dialTCP src=%s:%d dst=%s:%d HandleLocal=%v",
				la.Addr, la.Port, ra.Addr, ra.Port, ns.HandleLocal())
		}
	}

	n.applyTCPKeepalive(ep)
	return gonet.NewTCPConn(&wq, ep), nil
}

// NetDialWithModeB dials through the netstack and registers in ModeBTable before sending SYN.
// This ensures the forwarder can find the entry for local loopback cases.
func (n *Netstack) NetDialWithModeB(network, addr string, clientAddr string, inbound string, mapping *config.Mapping, modeBTable *ModeBTable) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	return n.NetDialWithModeBContext(ctx, network, addr, clientAddr, inbound, mapping, modeBTable)
}

// NetDialWithModeBContext is NetDialWithModeB with caller-provided
// cancellation/deadline for the connect phase.
func (n *Netstack) NetDialWithModeBContext(ctx context.Context, network, addr string, clientAddr string, inbound string, mapping *config.Mapping, modeBTable *ModeBTable) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dialStart := time.Now()
	util.LogModuleInfo("netstack", "[NETSTACK-DIAL] starting: network=%s addr=%s client=%s inbound=%s", network, addr, clientAddr, inbound)
	n.mu.Lock()
	running := n.running
	ns := n.ns
	n.mu.Unlock()

	if !running || ns == nil {
		util.LogModuleWarn("netstack", "[NETSTACK-DIAL] failed: netstack not running")
		return nil, fmt.Errorf("netstack not running")
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		util.LogModuleWarn("netstack", "[NETSTACK-DIAL] failed to parse addr %s: %v", addr, err)
		return nil, fmt.Errorf("netstack dial: parse addr: %w", err)
	}
	portNum, err := net.LookupPort(network, port)
	if err != nil {
		util.LogModuleWarn("netstack", "[NETSTACK-DIAL] failed to parse port %s: %v", port, err)
		return nil, fmt.Errorf("netstack dial: parse port: %w", err)
	}

	ip := net.ParseIP(host)
	if ip == nil {
		util.LogModuleWarn("netstack", "[NETSTACK-DIAL] failed: not an IP: %s", host)
		return nil, fmt.Errorf("netstack dial: not an IP: %s", host)
	}
	ip4 := ip.To4()
	if ip4 == nil {
		util.LogModuleWarn("netstack", "[NETSTACK-DIAL] failed: IPv6 not supported: %s", host)
		return nil, fmt.Errorf("netstack dial: IPv6 not supported: %s", host)
	}

	var arr [4]byte
	copy(arr[:], ip4)
	remoteAddr := tcpip.FullAddress{
		Addr: tcpip.AddrFrom4(arr),
		Port: uint16(portNum),
	}

	if network != "tcp" && network != "tcp4" {
		util.LogModuleWarn("netstack", "[NETSTACK-DIAL] failed: unsupported network: %s", network)
		return nil, fmt.Errorf("netstack dial: unsupported network: %s", network)
	}

	// Create endpoint and bind
	util.LogModuleDebug("netstack", "[NETSTACK-DIAL] creating endpoint for %s", addr)
	epCreateStart := time.Now()
	var wq waiter.Queue
	ep, tcpErr := ns.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if tcpErr != nil {
		util.LogModuleWarn("netstack", "[NETSTACK-DIAL] failed to create endpoint after %v: %v", time.Since(epCreateStart), tcpErr)
		return nil, fmt.Errorf("create endpoint: %s", tcpErr)
	}
	util.LogModuleDebug("netstack", "[NETSTACK-DIAL] endpoint created in %v", time.Since(epCreateStart))

	// Hand the real client address to the stack selector (Phaethon patch #16).
	// Without it the selector would see only this node's GIP as the source and
	// multi-owner egress choice could not stay stable per client.
	if clientAddr != "" {
		if cip := net.ParseIP(clientAddr); cip != nil {
			if cip4 := cip.To4(); cip4 != nil {
				var sarr [4]byte
				copy(sarr[:], cip4)
				if tcpEP, ok := ep.(*tcp.Endpoint); ok {
					tcpEP.RouteSrc = tcpip.AddrFrom4(sarr)
					util.LogModuleDebug("netstack", "[NETSTACK-DIAL] RouteSrc set to client %s", clientAddr)
				}
			}
		}
	}

	// Bind to GIP with port 0 to allocate source port
	localAddr := tcpip.FullAddress{
		Addr: n.dnsAddr,
		Port: 0,
	}
	bindStart := time.Now()
	if tcpErr := ep.Bind(localAddr); tcpErr != nil {
		util.LogModuleWarn("netstack", "[NETSTACK-DIAL] failed to bind after %v: %v", time.Since(bindStart), tcpErr)
		ep.Close()
		return nil, fmt.Errorf("bind: %s", tcpErr)
	}

	// Get allocated source port
	localAddr, tcpErr = ep.GetLocalAddress()
	if tcpErr != nil {
		util.LogModuleWarn("netstack", "[NETSTACK-DIAL] failed to get local address: %v", tcpErr)
		ep.Close()
		return nil, fmt.Errorf("get local address: %s", tcpErr)
	}
	srcPort := localAddr.Port
	util.LogModuleDebug("netstack", "[NETSTACK-DIAL] bound to local addr=%s srcPort=%d in %v", localAddr.Addr, srcPort, time.Since(bindStart))

	// Register in ModeBTable BEFORE connect (before SYN is sent)
	if modeBTable != nil {
		dstKey := net.JoinHostPort(host, port)
		modeBTable.Register(6, dstKey, srcPort, clientAddr, inbound, mapping)
		util.LogModuleDebug("netstack", "[NETSTACK-DIAL] registered ModeBTable before SYN: dst=%s srcPort=%d client=%s", dstKey, srcPort, clientAddr)
	}

	// Create wait queue entry for connect completion
	waitEntry, notifyCh := waiter.NewChannelEntry(waiter.WritableEvents)
	wq.EventRegister(&waitEntry)
	defer wq.EventUnregister(&waitEntry)

	select {
	case <-ctx.Done():
		util.LogModuleWarn("netstack", "[NETSTACK-DIAL] context done before connect")
		if modeBTable != nil {
			modeBTable.Unregister(6, net.JoinHostPort(host, port), srcPort)
		}
		ep.Close()
		return nil, ctx.Err()
	default:
	}

	// Now connect (sends SYN)
	util.LogModuleInfo("netstack", "[NETSTACK-DIAL] connecting to %s:%d (srcPort=%d)", host, portNum, srcPort)
	connectStart := time.Now()
	tcpErr = ep.Connect(remoteAddr)
	if _, ok := tcpErr.(*tcpip.ErrConnectStarted); ok {
		util.LogModuleDebug("netstack", "[NETSTACK-DIAL] connect in progress, waiting for completion")
		select {
		case <-ctx.Done():
			util.LogModuleWarn("netstack", "[NETSTACK-DIAL] context timeout while waiting for connect")
			if modeBTable != nil {
				modeBTable.Unregister(6, net.JoinHostPort(host, port), srcPort)
			}
			ep.Close()
			return nil, ctx.Err()
		case <-notifyCh:
			util.LogModuleDebug("netstack", "[NETSTACK-DIAL] connect notification received after %v", time.Since(connectStart))
		}
		tcpErr = ep.LastError()
	}
	connectDuration := time.Since(connectStart)
	if tcpErr != nil {
		util.LogModuleWarn("netstack", "[NETSTACK-DIAL] connect failed to %s:%d after %v: %v", host, portNum, connectDuration, tcpErr)
		// Unregister on connect failure
		if modeBTable != nil {
			dstKey := net.JoinHostPort(host, port)
			modeBTable.Unregister(6, dstKey, srcPort)
		}
		ep.Close()
		return nil, &net.OpError{
			Op:   "connect",
			Net:  "tcp",
			Addr: fullToTCPAddr(remoteAddr),
			Err:  fmt.Errorf("%s", tcpErr),
		}
	}

	totalDuration := time.Since(dialStart)
	util.LogModuleInfo("netstack", "[NETSTACK-DIAL] succeeded to %s:%d srcPort=%d connect=%v total=%v", host, portNum, srcPort, connectDuration, totalDuration)
	n.applyTCPKeepalive(ep)
	return gonet.NewTCPConn(&wq, ep), nil
}

// NetDialV2 dials a TCP connection with a per-endpoint RouteFunc (v2 data path).
// The RouteFunc is set on the endpoint before Connect, allowing the connection
// to bypass the stack-level RouteSelector and use proxy-specific IPIP routing.
func (n *Netstack) NetDialV2(network, addr string, routeFunc func() stack.RouteDecision) (net.Conn, error) {
	dialStart := time.Now()
	util.LogModuleInfo("netstack", "[NETSTACK-DIAL-V2] starting: network=%s addr=%s", network, addr)
	n.mu.Lock()
	running := n.running
	ns := n.ns
	n.mu.Unlock()

	if !running || ns == nil {
		return nil, fmt.Errorf("netstack not running")
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("netstack dial v2: parse addr: %w", err)
	}
	portNum, err := net.LookupPort(network, port)
	if err != nil {
		return nil, fmt.Errorf("netstack dial v2: parse port: %w", err)
	}

	ip := net.ParseIP(host)
	if ip == nil {
		return nil, fmt.Errorf("netstack dial v2: not an IP: %s", host)
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("netstack dial v2: IPv6 not supported: %s", host)
	}

	var arr [4]byte
	copy(arr[:], ip4)
	remoteAddr := tcpip.FullAddress{
		Addr: tcpip.AddrFrom4(arr),
		Port: uint16(portNum),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	if network != "tcp" && network != "tcp4" {
		return nil, fmt.Errorf("netstack dial v2: unsupported network: %s", network)
	}

	var wq waiter.Queue
	ep, tcpErr := ns.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if tcpErr != nil {
		return nil, fmt.Errorf("create endpoint: %s", tcpErr)
	}

	// Set the per-endpoint RouteFunc before Connect (Phaethon patch #13).
	// This allows v2 connections to bypass the stack-level RouteSelector
	// and use proxy-specific IPIP routing to the peer's LinkNIC.
	if routeFunc != nil {
		if tcpEP, ok := ep.(*tcp.Endpoint); ok {
			util.LogModuleInfo("netstack", "[NETSTACK-DIAL-V2] setting RouteFunc on tcp.Endpoint %p", tcpEP)
			tcpEP.RouteFunc = routeFunc
		} else {
			util.LogModuleError("netstack", "[NETSTACK-DIAL-V2] ERROR: endpoint is not *tcp.Endpoint, type=%T", ep)
		}
	}

	// Bind to GIP with port 0 to allocate source port
	localAddr := tcpip.FullAddress{
		Addr: n.dnsAddr,
		Port: 0,
	}
	if tcpErr := ep.Bind(localAddr); tcpErr != nil {
		ep.Close()
		return nil, fmt.Errorf("bind: %s", tcpErr)
	}

	localAddr, tcpErr = ep.GetLocalAddress()
	if tcpErr != nil {
		ep.Close()
		return nil, fmt.Errorf("get local address: %s", tcpErr)
	}

	waitEntry, notifyCh := waiter.NewChannelEntry(waiter.WritableEvents)
	wq.EventRegister(&waitEntry)
	defer wq.EventUnregister(&waitEntry)

	select {
	case <-ctx.Done():
		ep.Close()
		return nil, ctx.Err()
	default:
	}

	if routeFunc != nil {
		util.LogModuleInfo("netstack", "[NETSTACK-DIAL-V2] connecting to %s:%d with RouteFunc (IPIP)", host, portNum)
	} else {
		util.LogModuleInfo("netstack", "[NETSTACK-DIAL-V2] connecting to %s:%d without RouteFunc (direct)", host, portNum)
	}
	connectStart := time.Now()
	util.LogModuleInfo("netstack", "[NETSTACK-DIAL-V2] calling ep.Connect for %s:%d", host, portNum)
	tcpErr = ep.Connect(remoteAddr)
	util.LogModuleInfo("netstack", "[NETSTACK-DIAL-V2] ep.Connect returned: %v", tcpErr)
	if _, ok := tcpErr.(*tcpip.ErrConnectStarted); ok {
		util.LogModuleInfo("netstack", "[NETSTACK-DIAL-V2] connect started, waiting for completion")
		select {
		case <-ctx.Done():
			ep.Close()
			return nil, ctx.Err()
		case <-notifyCh:
			util.LogModuleInfo("netstack", "[NETSTACK-DIAL-V2] connect completed")
		}
		tcpErr = ep.LastError()
		util.LogModuleInfo("netstack", "[NETSTACK-DIAL-V2] last error: %v", tcpErr)
	}
	connectDuration := time.Since(connectStart)
	if tcpErr != nil {
		util.LogModuleError("netstack", "[NETSTACK-DIAL-V2] connect failed after %v: %v", connectDuration, tcpErr)
		ep.Close()
		return nil, &net.OpError{
			Op:   "connect",
			Net:  "tcp",
			Addr: fullToTCPAddr(remoteAddr),
			Err:  fmt.Errorf("%s", tcpErr),
		}
	}

	totalDuration := time.Since(dialStart)
	util.LogModuleInfo("netstack", "[NETSTACK-DIAL-V2] succeeded to %s:%d connect=%v total=%v", host, portNum, connectDuration, totalDuration)
	n.applyTCPKeepalive(ep)
	return gonet.NewTCPConn(&wq, ep), nil
}

// ResolveDomain resolves a domain name by sending a DNS query through the
// netstack UDP socket to the local hijacker (dnsAddr:53).
func (n *Netstack) ResolveDomain(domain string) (net.IP, error) {
	util.LogModuleDebug("netstack", "netstack: ResolveDomain called for domain=%s", domain)
	n.mu.Lock()
	ns := n.ns
	dnsAddr := n.dnsAddr
	n.mu.Unlock()
	if ns == nil {
		return nil, fmt.Errorf("netstack not running")
	}

	var wq waiter.Queue
	ep, err := ns.NewEndpoint(udp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: new endpoint: %v", domain, err)
	}
	defer ep.Close()

	if err := ep.Bind(tcpip.FullAddress{}); err != nil {
		return nil, fmt.Errorf("resolve %s: bind: %v", domain, err)
	}
	if err := ep.Connect(tcpip.FullAddress{Addr: dnsAddr, Port: 53}); err != nil {
		return nil, fmt.Errorf("resolve %s: connect: %v", domain, err)
	}

	// DIAG-DEBUG: log src/dst assigned by gVisor + stack HandleLocal().
	if la, lerr := ep.GetLocalAddress(); lerr == nil {
		if ra, rerr := ep.GetRemoteAddress(); rerr == nil {
			util.LogModuleInfo("netstack", "[DIAG-DEBUG] ResolveDomain udp src=%s:%d dst=%s:%d HandleLocal=%v",
				la.Addr, la.Port, ra.Addr, ra.Port, ns.HandleLocal())
		}
	}

	// Register waiter BEFORE write -- loopback delivery is synchronous.
	waitEntry, ch := waiter.NewChannelEntry(waiter.EventIn)
	wq.EventRegister(&waitEntry)
	defer wq.EventUnregister(&waitEntry)

	txID := uint16(time.Now().UnixNano())
	query := BuildDNSQuery(domain, txID)
	if _, err := ep.Write(&SlicePayload{Data: query}, tcpip.WriteOptions{}); err != nil {
		return nil, fmt.Errorf("resolve %s: write: %v", domain, err)
	}

	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		return nil, fmt.Errorf("resolve %s: timeout", domain)
	}

	var buf bytes.Buffer
	if _, err := ep.Read(&buf, tcpip.ReadOptions{}); err != nil {
		return nil, fmt.Errorf("resolve %s: read: %v", domain, err)
	}
	fakeIP, _ := ParseDNSResponseIP(buf.Bytes())
	if fakeIP == nil {
		return nil, fmt.Errorf("resolve %s: bad response", domain)
	}
	return fakeIP, nil
}

// ProbeMeshPeerDNS tests mesh data-plane liveness to a peer's GIP: an in-stack
// UDP socket (the ResolveDomainViaDNS shape) sends a DNS query through the
// RouteSelector LinkNIC egress. Any UDP reply within timeout means the round
// trip — out via the LinkNIC, back via mesh inbound — is alive. The payload is
// DNS-shaped because every node's hijacker answers on GIP:53; the reply
// content is not validated. StallMonitor L2 mesh leg.
func (n *Netstack) ProbeMeshPeerDNS(gip net.IP, timeout time.Duration) error {
	n.mu.Lock()
	ns := n.ns
	n.mu.Unlock()
	if ns == nil {
		return fmt.Errorf("netstack not running")
	}

	var wq waiter.Queue
	ep, err := ns.NewEndpoint(udp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if err != nil {
		return fmt.Errorf("probe %s: new endpoint: %v", gip, err)
	}
	defer ep.Close()
	if err := ep.Bind(tcpip.FullAddress{}); err != nil {
		return fmt.Errorf("probe %s: bind: %v", gip, err)
	}
	dst := tcpip.AddrFromSlice(gip.To4())
	if err := ep.Connect(tcpip.FullAddress{Addr: dst, Port: 53}); err != nil {
		return fmt.Errorf("probe %s: connect: %v", gip, err)
	}

	// Register waiter BEFORE write — delivery can be synchronous.
	waitEntry, ch := waiter.NewChannelEntry(waiter.EventIn)
	wq.EventRegister(&waitEntry)
	defer wq.EventUnregister(&waitEntry)

	query := BuildDNSQuery("probe.phn", uint16(time.Now().UnixNano()))
	if _, err := ep.Write(&SlicePayload{Data: query}, tcpip.WriteOptions{}); err != nil {
		return fmt.Errorf("probe %s: write: %v", gip, err)
	}

	select {
	case <-ch:
	case <-time.After(timeout):
		return fmt.Errorf("probe %s: timeout", gip)
	}
	var buf bytes.Buffer
	if _, err := ep.Read(&buf, tcpip.ReadOptions{}); err != nil {
		return fmt.Errorf("probe %s: read: %v", gip, err)
	}
	return nil
}

// ResolveDomainViaDNS resolves a domain name by sending a DNS query to a
// specific DNS server IP. Used by v2 mesh dialer to resolve domains via
// peer's DNS server, getting real IPs (not fake-IPs).
func (n *Netstack) ResolveDomainViaDNS(domain string, dnsServer net.IP) ([]net.IP, error) {
	util.LogModuleDebug("netstack", "ResolveDomainViaDNS: domain=%s dns=%s", domain, dnsServer)
	n.mu.Lock()
	ns := n.ns
	n.mu.Unlock()
	if ns == nil {
		return nil, fmt.Errorf("netstack not running")
	}

	dnsServerAddr := tcpip.AddrFromSlice(dnsServer.To4())

	var wq waiter.Queue
	ep, err := ns.NewEndpoint(udp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if err != nil {
		return nil, fmt.Errorf("resolve %s via %s: new endpoint: %v", domain, dnsServer, err)
	}
	defer ep.Close()

	if err := ep.Bind(tcpip.FullAddress{}); err != nil {
		return nil, fmt.Errorf("resolve %s via %s: bind: %v", domain, dnsServer, err)
	}
	// Connect to the remote DNS server (not local hijacker)
	if err := ep.Connect(tcpip.FullAddress{Addr: dnsServerAddr, Port: 53}); err != nil {
		return nil, fmt.Errorf("resolve %s via %s: connect: %v", domain, dnsServer, err)
	}

	// Register waiter BEFORE write
	waitEntry, ch := waiter.NewChannelEntry(waiter.EventIn)
	wq.EventRegister(&waitEntry)
	defer wq.EventUnregister(&waitEntry)

	txID := uint16(time.Now().UnixNano())
	query := BuildDNSQuery(domain, txID)
	if _, err := ep.Write(&SlicePayload{Data: query}, tcpip.WriteOptions{}); err != nil {
		// Diagnostic: distinguish stack-teardown abort (engine restart) from
		// route invalidation — the two sole producers of ErrInvalidEndpointState.
		n.mu.Lock()
		stackSwapped := n.ns != ns
		n.mu.Unlock()
		util.LogModuleError("netstack", "[DNS-RESOLVE-FAIL] domain=%s dns=%s err=%v stackSwapped=%v",
			domain, dnsServer, err, stackSwapped)
		return nil, fmt.Errorf("resolve %s via %s: write: %v", domain, dnsServer, err)
	}

	// Fail fast: the mesh leg is either usable or it is not. A long wait
	// occupies a dial goroutine for the whole timeout, so keep it short and
	// let the caller retry.
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		return nil, fmt.Errorf("resolve %s via %s: timeout", domain, dnsServer)
	}

	var buf bytes.Buffer
	if _, err := ep.Read(&buf, tcpip.ReadOptions{}); err != nil {
		return nil, fmt.Errorf("resolve %s via %s: read: %v", domain, dnsServer, err)
	}

	// Parse all IPs from response (not just first)
	ips := ParseDNSResponseIPs(buf.Bytes())
	if len(ips) == 0 {
		return nil, fmt.Errorf("resolve %s via %s: no IPs in response", domain, dnsServer)
	}
	util.LogModuleDebug("netstack", "ResolveDomainViaDNS: %s -> %v", domain, ips)
	return ips, nil
}

// QueryInternalDNS sends a raw DNS query to the TUN DNS hijacker and returns
// the raw response bytes.
func (n *Netstack) QueryInternalDNS(query []byte) ([]byte, error) {
	if !n.IsRunning() || n.ns == nil {
		return nil, fmt.Errorf("netstack not running")
	}

	remoteAddr := tcpip.FullAddress{NIC: 1, Addr: n.dnsAddr, Port: 53}
	conn, err := gonet.DialUDP(n.ns, nil, &remoteAddr, ipv4.ProtocolNumber)
	if err != nil {
		return nil, fmt.Errorf("dial internal dns fail: %v", err)
	}
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return nil, fmt.Errorf("set deadline fail: %v", err)
	}

	if _, err := conn.Write(query); err != nil {
		return nil, fmt.Errorf("write fail: %v", err)
	}

	resp := make([]byte, 512)
	readN, err := conn.Read(resp)
	if err != nil {
		return nil, fmt.Errorf("read fail: %v", err)
	}
	return resp[:readN], nil
}

// AddHTunnelEndpoint creates a link.Endpoint for an h_tunnel proxy and registers
// it with the netstack.
func (n *Netstack) AddHTunnelEndpoint(proxyName string, peer PeerSender) error {
	n.htunnelMu.Lock()
	defer n.htunnelMu.Unlock()

	if n.htunnelEndpoints == nil {
		n.htunnelEndpoints = make(map[string]*HTunnelEndpoint)
	}
	if _, exists := n.htunnelEndpoints[proxyName]; exists {
		return nil
	}

	if n.ns == nil {
		return fmt.Errorf("netstack not initialized")
	}

	nicID := tcpip.NICID(100 + n.htunnelNextNICID.Add(1))
	ep := NewHTunnelEndpoint(nicID, peer)

	if err := n.ns.CreateNIC(nicID, ep); err != nil {
		return fmt.Errorf("create h_tunnel NIC: %v", err)
	}

	n.ns.SetPromiscuousMode(nicID, true)
	n.ns.SetSpoofing(nicID, true)

	n.htunnelEndpoints[proxyName] = ep
	util.LogModuleInfo("netstack", "[HTUNNEL-EP] added endpoint for proxy %s (NIC=%d)", proxyName, nicID)
	return nil
}

// RemoveHTunnelEndpoint removes and closes the h_tunnel endpoint for a proxy.
func (n *Netstack) RemoveHTunnelEndpoint(proxyName string) {
	n.htunnelMu.Lock()
	defer n.htunnelMu.Unlock()

	ep, ok := n.htunnelEndpoints[proxyName]
	if !ok {
		return
	}

	ep.Close()
	if n.ns != nil {
		n.ns.RemoveNIC(ep.NicID())
	}
	delete(n.htunnelEndpoints, proxyName)
	util.LogModuleInfo("netstack", "[HTUNNEL-EP] removed endpoint for proxy %s (NIC=%d)", proxyName, ep.NicID())
}

// HTunnelEndpoint returns the h_tunnel endpoint for a proxy, or nil if not found.
func (n *Netstack) HTunnelEndpoint(proxyName string) *HTunnelEndpoint {
	n.htunnelMu.RLock()
	defer n.htunnelMu.RUnlock()
	return n.htunnelEndpoints[proxyName]
}

// logPacketCounts periodically logs packet counters for diagnostics.
func (n *Netstack) logPacketCounts() {
	defer n.wg.Done()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-n.closeCh:
			return
		case <-ticker.C:
			util.LogModuleDebug("netstack", "netstack counters: read=%d write=%d", n.ReadPackets.Load(), n.WritePackets.Load())
		}
	}
}

// acceptTCP accepts TCP connections from netstack and delegates to the callback.
func (n *Netstack) acceptTCP() {
	defer n.wg.Done()
	util.LogModuleInfo("netstack", "[TCP-DEBUG] acceptTCP goroutine started, registering TCP forwarder...")

	fwd := tcp.NewForwarder(n.ns, 0, 1024, func(r *tcp.ForwarderRequest) {
		id := r.ID()
		// Compute correlation ID for trace linking
		corrID := fmt.Sprintf("%s:%d->%s:%d",
			net.IP(id.RemoteAddress.AsSlice()), id.RemotePort,
			net.IP(id.LocalAddress.AsSlice()), id.LocalPort)
		util.LogModuleInfo("netstack", "[TCP-DEBUG] TCP forwarder CALLBACK entered local=%s:%d remote=%s:%d",
			net.IP(id.LocalAddress.AsSlice()), id.LocalPort,
			net.IP(id.RemoteAddress.AsSlice()), id.RemotePort)
		if ForwardingTraceEnabled() {
			util.LogModuleInfo("netstack", "[TCP-DEBUG] [%s] tcp forwarder called local=%s:%d remote=%s:%d",
				corrID, net.IP(id.LocalAddress.AsSlice()), id.LocalPort,
				net.IP(id.RemoteAddress.AsSlice()), id.RemotePort)
		}
		var wq waiter.Queue
		if ForwardingTraceEnabled() {
			util.LogModuleInfo("netstack", "[TCP-DEBUG] [%s] calling CreateEndpoint...", corrID)
		}
		ep, err := r.CreateEndpoint(&wq)
		if ForwardingTraceEnabled() {
			util.LogModuleInfo("netstack", "[TCP-DEBUG] [%s] CreateEndpoint returned err=%v", corrID, err)
		}
		if err != nil {
			util.LogModuleWarn("netstack", "[TCP-DEBUG] [%s] tcp CreateEndpoint fail: %v (local=%s:%d remote=%s:%d)",
				corrID, err, net.IP(id.LocalAddress.AsSlice()), id.LocalPort,
				net.IP(id.RemoteAddress.AsSlice()), id.RemotePort)
			r.Complete(true)
			return
		}
		if ForwardingTraceEnabled() {
			util.LogModuleInfo("netstack", "[TCP-DEBUG] [%s] CreateEndpoint succeeded, calling handleConn async", corrID)
		}
		r.Complete(false)

		// Set TCP keepalive on inbound connection
		n.applyTCPKeepalive(ep)

		conn := gonet.NewTCPConn(&wq, ep)
		dstIP := net.IP(id.LocalAddress.AsSlice())
		dstAddr := dstIP.String()
		dstPort := int(id.LocalPort)
		srcPort := int(id.RemotePort)
		srcIP := net.IP(id.RemoteAddress.AsSlice())
		srcIP = n.resolveOriginalSrc(6, srcIP, dstIP, uint16(id.LocalPort), id.RemotePort)
		srcAddr := srcIP.String()
		inbound := ""
		var modeBMapping *config.Mapping
		if n.callbacks != nil && n.callbacks.LookupModeB != nil {
			if clientAddr, modeBInbound, mapping := n.callbacks.LookupModeB(6, dstIP, id.LocalPort, id.RemotePort); clientAddr != "" {
				srcAddr = clientAddr
				inbound = modeBInbound
				modeBMapping = mapping
			}
		}

		// Diagnostic: log connections involving mesh peers or advertised routes
		if n.callbacks != nil && n.callbacks.IsMeshIP != nil {
			isMeshIP := n.callbacks.IsMeshIP(dstIP)
			isMeshSrc := n.callbacks.IsMeshIP(srcIP)
			if isMeshSrc && !isMeshIP {
				if modeBMapping != nil {
					util.LogModuleInfo("netstack", "[TCP-DIAG] advertised route conn: src=%s dst=%s:%d modeB=%s inbound=%s",
						srcAddr, dstAddr, dstPort, modeBMapping.Name, inbound)
				} else {
					util.LogModuleInfo("netstack", "[TCP-DIAG] gateway fwd conn: src=%s dst=%s:%d (no modeB)",
						srcAddr, dstAddr, dstPort)
				}
			} else if !isMeshIP && modeBMapping != nil {
				util.LogModuleInfo("netstack", "[TCP-DIAG] advertised route conn: src=%s dst=%s:%d modeB=%s inbound=%s",
					srcAddr, dstAddr, dstPort, modeBMapping.Name, inbound)
			}
		}

		if n.callbacks != nil && n.callbacks.HandleTCPConn != nil {
			util.LogModuleInfo("netstack", "[HANDLECONN-LAUNCH] [%s] launching goroutine for HandleTCPConn callback", corrID)
			go func() {
				util.LogModuleInfo("netstack", "[HANDLECONN-GOROUTINE] [%s] goroutine STARTED", corrID)
				defer func() {
					if r := recover(); r != nil {
						util.LogModuleWarn("netstack", "[HANDLECONN-PANIC] [%s] panic recovered: %v", corrID, r)
					}
					ep.Close()
					conn.Close()
				}()
				util.LogModuleInfo("netstack", "[HANDLECONN-CALL] [%s] calling HandleTCPConn callback now", corrID)
				if n.callbacks.HandleTCPConn == nil {
					util.LogModuleError("netstack", "[HANDLECONN-NIL] [%s] HandleTCPConn callback is NIL!", corrID)
				} else {
					util.LogModuleInfo("netstack", "[HANDLECONN-PRE] [%s] about to invoke callback, conn=%v src=%s:%d dst=%s:%d", corrID, conn != nil, srcAddr, srcPort, dstAddr, dstPort)
					n.callbacks.HandleTCPConn(conn, srcAddr, srcPort, dstAddr, dstPort, inbound, modeBMapping)
					util.LogModuleInfo("netstack", "[HANDLECONN-RETURN] [%s] HandleTCPConn callback returned", corrID)
				}
			}()
			util.LogModuleInfo("netstack", "[HANDLECONN-LAUNCHED] [%s] goroutine launched successfully", corrID)
		} else {
			util.LogModuleWarn("netstack", "[HANDLECONN-SKIP] [%s] HandleTCPConn callback is nil, closing connection", corrID)
			ep.Close()
			conn.Close()
		}
	})

	n.ns.SetTransportProtocolHandler(tcp.ProtocolNumber, fwd.HandlePacket)
	util.LogModuleInfo("netstack", "[NETSTACK] TCP forwarder registered for protocol %d", tcp.ProtocolNumber)

	<-n.closeCh
}

// acceptUDP accepts UDP datagrams from netstack and delegates to the callback.
func (n *Netstack) acceptUDP() {
	defer n.wg.Done()

	fwd := udp.NewForwarder(n.ns, func(r *udp.ForwarderRequest) {
		go func() {
			var wq waiter.Queue
			ep, err := r.CreateEndpoint(&wq)
			if err != nil {
				return
			}
			defer ep.Close()

			id := r.ID()
			dstIP := net.IP(id.LocalAddress.AsSlice())
			dstAddr := dstIP.String()
			dstPort := int(id.LocalPort)
			srcIP := net.IP(id.RemoteAddress.AsSlice())
			srcIP = n.resolveOriginalSrc(17, srcIP, dstIP, uint16(id.LocalPort), id.RemotePort)
			srcAddr := srcIP.String()
			inbound := ""
			var modeBMapping *config.Mapping
			if n.callbacks != nil && n.callbacks.LookupModeB != nil {
				if clientAddr, modeBInbound, mapping := n.callbacks.LookupModeB(17, dstIP, id.LocalPort, id.RemotePort); clientAddr != "" {
					srcAddr = clientAddr
					inbound = modeBInbound
					modeBMapping = mapping
				}
			}

			conn := gonet.NewUDPConn(&wq, ep)
			defer conn.Close()

			if n.callbacks != nil && n.callbacks.HandleUDPConn != nil {
				n.callbacks.HandleUDPConn(conn, srcAddr, dstAddr, dstPort, inbound, modeBMapping)
			}
		}()
	})

	n.ns.SetTransportProtocolHandler(udp.ProtocolNumber, fwd.HandlePacket)

	<-n.closeCh
}

// writeLoop reads outbound packets from NIC 1 (TUN channel endpoint) and
// writes them to the TUN device. Per design §1.2, the route table only routes
// host-facing destinations (own subnet, VIP, host LAN) to NIC 1 — mesh
// destinations egress via Link NICs and never appear here:
//   - own subnet / host LAN / other -> TUN (forwarder replies, DNAT returns)
//   - other mesh subnets            -> drop + log (misroute; defensive)
//
// Per-round scheduling limits for the TUN egress scheduler (D26):
//   - the high-priority queue (ICMP/DNS) is fully drained first;
//   - the low-priority queue (TCP and other data) is written in bounded
//     batches so newly arrived control packets are picked up quickly;
//   - the total queued backlog is capped: anything beyond it stays in the
//     channel endpoint queue, which provides natural backpressure.
const (
	writeLoopLoQuota  = 32
	writeLoopQueueMax = 2048
)

// classifyWritePriority reports whether an egress packet must go into the
// high-priority queue: ICMP and DNS (UDP port 53, either direction). Everything
// else — in practice TCP data and non-DNS UDP — is low priority. Unknown or
// malformed packets are treated as high priority so they are never delayed.
func classifyWritePriority(pkt *stack.PacketBuffer) bool {
	// Read the IPv4 header straight from the packet's views (no flattening).
	var hdr [24]byte
	n := 0
	for _, s := range pkt.AsSlices() {
		if n >= len(hdr) {
			break
		}
		n += copy(hdr[n:], s)
	}
	if n < 20 || hdr[0]>>4 != 4 {
		return true
	}
	proto := hdr[9]
	if proto == 1 { // ICMP
		return true
	}
	if proto == 17 { // UDP: DNS gets priority
		hl := int(hdr[0]&0x0f) * 4
		if hl >= 20 && n >= hl+4 {
			srcPort := uint16(hdr[hl])<<8 | uint16(hdr[hl+1])
			dstPort := uint16(hdr[hl+2])<<8 | uint16(hdr[hl+3])
			return srcPort == 53 || dstPort == 53
		}
	}
	return false
}

func (n *Netstack) writeLoop() {
	defer n.wg.Done()

	util.LogModuleInfo("netstack", "[WRITELOOP] started (linkEP=%T, writeLoopDevice=%v)", n.linkEP, n.WriteLoopDevice != nil)

	closeCh := n.WriteLoopCloseCh()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-closeCh:
			cancel()
		case <-n.closeCh:
			cancel()
		}
	}()

	var hi, lo []*stack.PacketBuffer

	// dropAll releases every queued packet (used when the loop exits).
	dropAll := func() {
		for _, p := range hi {
			p.DecRef()
		}
		for _, p := range lo {
			p.DecRef()
		}
		hi, lo = nil, nil
	}

	// flush writes the high-priority queue entirely, then one bounded batch of
	// low-priority packets. Returns false when the loop must exit.
	flush := func() bool {
		for len(hi) > 0 {
			batch := hi
			hi = nil
			for i, p := range batch {
				if !n.handleWriteLoopPacket(p) {
					for _, rest := range batch[i+1:] {
						rest.DecRef()
					}
					dropAll()
					return false
				}
			}
		}
		if len(lo) > 0 {
			cnt := len(lo)
			if cnt > writeLoopLoQuota {
				cnt = writeLoopLoQuota
			}
			batch := lo[:cnt]
			for i, p := range batch {
				if !n.handleWriteLoopPacket(p) {
					for _, rest := range batch[i+1:] {
						rest.DecRef()
					}
					for _, rest := range lo[cnt:] {
						rest.DecRef()
					}
					hi, lo = nil, nil
					return false
				}
			}
			lo = append(lo[:0], lo[cnt:]...)
		}
		return true
	}

	for {
		// Block for the next packet, then drain everything already queued.
		pkt := n.linkEP.ReadContext(ctx)
		if pkt == nil {
			util.LogModuleInfo("netstack", "[WRITELOOP] ReadContext returned nil, exiting")
			dropAll()
			return
		}
		if classifyWritePriority(pkt) {
			hi = append(hi, pkt)
		} else {
			lo = append(lo, pkt)
		}
		for len(hi)+len(lo) < writeLoopQueueMax {
			p := n.linkEP.Read()
			if p == nil {
				break
			}
			if classifyWritePriority(p) {
				hi = append(hi, p)
			} else {
				lo = append(lo, p)
			}
		}

		if !flush() {
			return
		}
	}
}

// handleWriteLoopPacket processes one outbound packet for writeLoop: flattens,
// drops misrouted mesh-destined packets, writes host-facing packets to the TUN
// device. Returns false when closeCh fired (the packet is already DecRef'd).
func (n *Netstack) handleWriteLoopPacket(pkt *stack.PacketBuffer) bool {
	buf := pkt.ToBuffer()
	// ToBuffer takes a reference on the packet's chunks; release it on every
	// return path (C2). The packet itself is DecRef'd below.
	defer buf.Release()
	data := buf.Flatten()

	if len(data) < 20 || (data[0]>>4) != 4 {
		n.WriteLoopNonIPv4Drops.Add(1)
		pkt.DecRef()
		return true
	}

	// Forwarded flows have no TCP endpoint to derive MSS from the route, so
	// clamp SYN/SYN-ACK options to the overlay MTU before the host kernel sees
	// them. Without this the LAN peer keeps a 1500-byte MSS and every full
	// segment written to the 1400-byte TUN is dropped on ingress.
	ClampTCPSMSS(data, InnerMTU)

	dstIP := net.IP(data[16:20])
	srcIP := net.IP(data[12:16])

	hl := int(data[0]&0x0f) * 4
	pktNum := n.WritePackets.Load()

	// DIAG-DEBUG: always log any packet that touches the local GIP so we
	// can verify whether DNS / stack-originated packets escape via TUN and
	// (if so) whether they return via OS loopback. This captures ResolveDomain
	//'s UDP query (src=GIP, dst=GIP) — the smoking gun for HandleLocal=false.
	isGIPSrc := false
	isGIPDst := false
	if n.dnsAddr != (tcpip.Address{}) {
		gipBytes := n.dnsAddr.As4()
		isGIPSrc = bytes.Equal(data[12:16], gipBytes[:])
		isGIPDst = bytes.Equal(data[16:20], gipBytes[:])
	}
	if isGIPSrc || isGIPDst {
		util.LogModuleInfo("netstack", "[DIAG-DEBUG] GIP-touch pkt#%d: %s:%d -> %s:%d (proto=%d len=%d, MeshSubnetContains=%v)",
			pktNum, srcIP, portAt(data, hl), dstIP, portAt(data, hl+2),
			data[9], len(data),
			n.meshSubnet != nil && n.meshSubnet.Contains(dstIP))
	}

	if pktNum < 50 || pktNum%1000 == 0 {
		util.LogModuleInfo("netstack", "[WRITELOOP] pkt#%d: %s:%d -> %s:%d (proto=%d len=%d)",
			pktNum, srcIP, portAt(data, hl), dstIP, portAt(data, hl+2),
			data[9], len(data))
	}

	// Mesh-internal destinations must egress via Link NICs. A packet with
	// such a destination on NIC 1 means routing sent it the wrong way
	// (nothing in the route table can produce this) — drop it rather than
	// loop it back through the TUN.
	if n.meshMgr != nil && n.meshMgr.IsMeshSubnetAddress(dstIP) &&
		(n.meshSubnet == nil || !n.meshSubnet.Contains(dstIP)) {
		if pktNum < 50 || pktNum%1000 == 0 || isGIPSrc || isGIPDst {
			util.LogModuleWarn("netstack", "[WRITELOOP] dropped mesh-destined pkt#%d on TUN egress: %s -> %s (should egress via Link NIC)",
				pktNum, srcIP, dstIP)
		}
		pkt.DecRef()
		return true
	}

	// VIP is the SNAT/conntrack transit address only; it is not bound to any
	// NIC. A packet still addressed to VIP after reverse NAT has no valid
	// egress and must be dropped, otherwise it would be written to the TUN
	// and (with TUN forwarding enabled) fed back into the stack.
	if n.meshSubnet != nil {
		if vip := CalculateVIP(n.meshSubnet); vip != nil && dstIP.Equal(vip) {
			if pktNum < 50 || pktNum%1000 == 0 {
				util.LogModuleWarn("netstack", "[WRITELOOP] dropped unmatched VIP-destined pkt#%d on TUN egress: %s -> %s",
					pktNum, srcIP, dstIP)
			}
			n.TunWriteDrops.Add(1)
			pkt.DecRef()
			return true
		}
	}

	// Everything else is host-facing: forwarder replies (dst=hostIP/fakeIP
	// inside the own subnet), bypass-gateway DNAT returns (dst=LAN client),
	// DNS hijacker replies. Write to the TUN device.
	if n.WriteLoopDevice != nil {
		if _, err := n.WriteLoopDevice.Write(data); err != nil {
			if isGIPSrc || isGIPDst {
				util.LogModuleInfo("netstack", "[DIAG-DEBUG] GIP-touch pkt#%d TUN write FAILED: %s:%d -> %s:%d err=%v",
					pktNum, srcIP, portAt(data, hl), dstIP, portAt(data, hl+2), err)
			}
			select {
			case <-n.closeCh:
				pkt.DecRef()
				return false
			default:
				n.TunWriteDrops.Add(1)
				util.LogModuleWarn("netstack", "netstack: write error: %v", err)
			}
		} else {
			n.WritePackets.Add(1)
			if pktNum < 50 || pktNum%1000 == 0 {
				util.LogModuleInfo("netstack", "[WRITELOOP] wrote pkt#%d to TUN: %s:%d -> %s:%d",
					pktNum, srcIP, portAt(data, hl), net.IP(data[16:20]), portAt(data, hl+2))
			}
			if isGIPSrc || isGIPDst {
				util.LogModuleInfo("netstack", "[DIAG-DEBUG] GIP-touch pkt#%d WROTE to TUN: %s:%d -> %s:%d",
					pktNum, srcIP, portAt(data, hl), dstIP, portAt(data, hl+2))
			}
			if n.callbacks != nil && n.callbacks.StatsNotify != nil {
				n.callbacks.StatsNotify()
			}
		}
	} else {
		n.WriteLoopNoDeviceDrops.Add(1)
		if pktNum < 50 {
			util.LogModuleWarn("netstack", "[WRITELOOP] WriteLoopDevice is nil, pkt#%d dropped: %s -> %s", pktNum, srcIP, dstIP)
		}
	}

	pkt.DecRef()
	return true
}

// TCPStats returns gVisor TCP transport-layer counters (aggregate over all
// connections). Loss/recovery signals only — read-only forensics for the
// inner-stream reordering investigation.
func (n *Netstack) TCPStats() map[string]uint64 {
	out := make(map[string]uint64)
	if n == nil || n.ns == nil {
		return out
	}
	t := n.ns.Stats().TCP
	put := func(name string, c *tcpip.StatCounter) {
		if c != nil {
			out[name] = c.Value()
		}
	}
	put("valid_segments_received", t.ValidSegmentsReceived)
	put("invalid_segments_received", t.InvalidSegmentsReceived)
	put("segments_sent", t.SegmentsSent)
	put("segment_send_errors", t.SegmentSendErrors)
	put("retransmits", t.Retransmits)
	put("fast_retransmit", t.FastRetransmit)
	put("slow_start_retransmits", t.SlowStartRetransmits)
	put("fast_recovery", t.FastRecovery)
	put("sack_recovery", t.SACKRecovery)
	put("timeouts", t.Timeouts)
	put("spurious_recovery", t.SpuriousRecovery)
	put("spurious_rto_recovery", t.SpuriousRTORecovery)
	put("spurious_recovery_undo", t.SpuriousRecoveryUndo)
	put("segments_acked_with_dsack", t.SegmentsAckedWithDSACK)
	put("checksum_errors", t.ChecksumErrors)
	put("resets_received", t.ResetsReceived)
	put("established_resets", t.EstablishedResets)
	put("active_openings", t.ActiveConnectionOpenings)
	put("passive_openings", t.PassiveConnectionOpenings)
	return out
}

// TCPFlowDSACKSum returns the aggregate DSACK count across all live gVisor
// TCP endpoints. Used to attribute stack-wide DSACK stats to per-flow state.
func (n *Netstack) TCPFlowDSACKSum() uint64 {
	if n == nil || n.ns == nil {
		return 0
	}
	var sum uint64
	for _, f := range tcp.DumpTCPFlowDebug(nil) {
		sum += f.DSACKCount
	}
	return sum
}

// TCPFlowDebug snapshots internal state of every live gVisor TCP endpoint.
// A nil filter dumps all endpoints.
func (n *Netstack) TCPFlowDebug(filter func(local, remote tcpip.FullAddress) bool) []tcp.TCPFlowDebugInfo {
	if n == nil || n.ns == nil {
		return nil
	}
	return tcp.DumpTCPFlowDebug(filter)
}

// DropStats returns TUN write failures and NIC1 outbound-queue tail drops.
// Both are packet-loss signals that were previously log-only / fully silent.
func (n *Netstack) DropStats() (tunWriteDrops, nicTxDrops uint64) {
	tunWriteDrops = n.TunWriteDrops.Load()
	if n.linkEP != nil {
		nicTxDrops = uint64(n.linkEP.DroppedPackets())
	}
	return
}

// portAt extracts a 16-bit port at the given byte offset (0 if out of range).
func portAt(data []byte, offset int) uint16 {
	if len(data) < offset+2 {
		return 0
	}
	return uint16(data[offset])<<8 | uint16(data[offset+1])
}

// fullToTCPAddr converts a tcpip.FullAddress to a net.TCPAddr
func fullToTCPAddr(addr tcpip.FullAddress) *net.TCPAddr {
	return &net.TCPAddr{
		IP:   net.IP(addr.Addr.AsSlice()),
		Port: int(addr.Port),
	}
}

// logTCPPacket logs TCP packet details for debugging
func logTCPPacket(prefix string, data []byte) {
	if len(data) < 20 {
		return
	}
	srcIP := net.IP(data[12:16])
	dstIP := net.IP(data[16:20])
	headerLen := int(data[0]&0x0f) * 4
	if len(data) < headerLen+20 {
		util.LogModuleDebug("netstack", "%s %s -> %s (TCP header too short)", prefix, srcIP, dstIP)
		return
	}
	srcPort := uint16(data[headerLen])<<8 | uint16(data[headerLen+1])
	dstPort := uint16(data[headerLen+2])<<8 | uint16(data[headerLen+3])
	seq := uint32(data[headerLen+4])<<24 | uint32(data[headerLen+5])<<16 | uint32(data[headerLen+6])<<8 | uint32(data[headerLen+7])
	ack := uint32(data[headerLen+8])<<24 | uint32(data[headerLen+9])<<16 | uint32(data[headerLen+10])<<8 | uint32(data[headerLen+11])
	flags := data[headerLen+13]
	flagStr := ""
	if flags&0x02 != 0 {
		flagStr += "SYN "
	}
	if flags&0x10 != 0 {
		flagStr += "ACK "
	}
	if flags&0x01 != 0 {
		flagStr += "FIN "
	}
	if flags&0x04 != 0 {
		flagStr += "RST "
	}
	util.LogModuleDebug("netstack", "%s %s:%d -> %s:%d [%s] seq=%d ack=%d len=%d",
		prefix, srcIP, srcPort, dstIP, dstPort, flagStr, seq, ack, len(data))
}
