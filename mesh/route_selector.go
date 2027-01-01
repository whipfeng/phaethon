package mesh

import (
	"net"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/stack"

	"phaethon/util"
)

// SelectRouteResult is the decision returned by RouteSelectorConfig.SelectRoute.
// It is consulted from the RouteSelector for branches 2 (mesh subnet, no IPIP)
// and 3 (non-mesh advertised route, IPIP encapsulated).
//
// NeedIPIP distinguishes the two branches:
//   - false → branch 2 (mesh target). Cacheable=false in the resulting
//     RouteSelector decision because topology changes can shift the next-hop
//     Link NIC (Dijkstra recompute).
//   - true  → branch 3 (advertised non-mesh). Cacheable=true because the
//     egress node selection is static per prefix.
type SelectRouteResult struct {
	LinkNIC    tcpip.NICID
	EgressEIP  net.IP // only meaningful when NeedIPIP=true
	NeedIPIP   bool
	LocalStack bool // true = deliver to local stack (for locally-owned advertised routes)
	// TargetNodeID is the node owning the destination route (egress node).
	// Filled for both branch 2 (mesh) and branch 3 (IPIP); consumed by
	// Netstack.MeshEgressNode for display-only connlog labeling.
	TargetNodeID string
	// LegMTU is the minimum declared underlay path MTU along the chosen path
	// (0 = unconstrained). Branch 2/3 turn it into the decision's inner
	// budget; a direct route uses its single link's declaration.
	LegMTU uint16
	// InnerMTU overrides the derived inner budget (E2E subtracts its own
	// header/tag overhead). Zero keeps the legacy InnerBudgetForPath result.
	InnerMTU uint32
}

// SelectRouteFunc decides how to route a non-local destination.
//
// src is the packet's original source (pre-SNAT) when known; it is nil when
// the source is genuinely unknown (locally generated traffic / display
// lookups). Only the IPIP branch (non-mesh advertised prefixes) elects among
// owners and uses it; mesh prefixes have a single owner and local branches are
// fixed, so neither runs owner selection at all.
//
// Returns ok=true with a non-zero LinkNIC for both branches 2 (mesh) and
// 3 (non-mesh advertised). ok=false means "no opinion" — RouteSelector then
// falls through to branch 4 (default NIC 1 fallback).
type SelectRouteFunc func(src, dst net.IP) (SelectRouteResult, bool)

// RouteSelectorConfig holds the configuration for NewRouteSelector.
//
// LocalStack is consumed by both FindRoute and handleValidatedPacket: it marks
// destinations handled by the local proxy/service stack. EgressNIC selects the
// NIC for ordinary forwarding; conntrack return packets instead use their
// recorded OutputNICName and bypass this destination-only policy.
//
// Configure the callback to return SelectRouteResult with:
//
//	LinkNIC != 0  → route built via that NIC (direct for branch 2, IPIP for branch 3)
//	NeedIPIP=true → encapsulate inner packet in IPIP outer dst=EgressEIP
type RouteSelectorConfig struct {
	// LocalSubnet is the local node's mesh subnet (e.g., 100.70.0.0/16).
	// All addresses inside it (fakeIP/VIP/GIP/hostIP/EIP) match branch 1.
	LocalSubnet *net.IPNet

	// LocalVIP = subnet + 1. It is a conntrack/SNAT transit address, not a
	// local service address, so RouteSelector marks it LocalStack=false. It must
	// match the address the Input-chain SNAT rewrites inbound client sources to.
	LocalVIP tcpip.Address
	// LocalGIP = subnet + 3 (DNS/admin listen). Optional defensive match.
	LocalGIP tcpip.Address

	// IsFakeIP checks if an IP is a fakeIP allocated from the local pool
	// (excludes reserved infrastructure addresses). Defensive match —
	// LocalSubnet.Contains already covers the alloc range.
	IsFakeIP func(ip net.IP) bool

	// SelectRoute picks the egress path for non-local destinations
	// (branches 2 + 3). It is the caller's job to encapsulate topology
	// selection (Dijkstra next-hop, advertised-route lookup) into this
	// callback.
	SelectRoute SelectRouteFunc

	// IsMeshSubnet reports whether dst belongs to a node's assigned mesh
	// subnet (LSDB ownership). When true but no route matched (link down,
	// topology not converged), the packet is explicitly dropped and reported
	// instead of being silently absorbed as an unknown local destination (D27).
	// The configured network pool is deliberately not used: node subnets are
	// planned arbitrarily and need not share one network.
	IsMeshSubnet func(ip net.IP) bool
	// OnMeshUnreachable is invoked for each such drop (counter/log hook).
	OnMeshUnreachable func(dst net.IP)
}

// NewRouteSelector creates a RouteSelector per design §2.3 (4 branches).
//
// Branch resolution:
//
//  1. Local mesh subnet     → EgressNIC=1, LocalStack=(dst != VIP)
//  2. Mesh subnet           → SelectRoute(), Link NIC direct
//  3. Non-mesh advertised   → SelectRoute(), Link NIC + IPIP
//  4. Default fallback      → EgressNIC=1, LocalStack=true
//
// LocalStack unifies local delivery and in-stack loopback. EgressNIC remains
// necessary to construct routes even for LocalStack destinations. VIP is
// excluded because it is only the Input-SNAT/conntrack transit address: a
// packet still addressed to VIP must leave NIC 1. Conntrack return packets
// carry OutputNICName and bypass this destination-only selector entirely.
func NewRouteSelector(cfg *RouteSelectorConfig) stack.RouteSelector {
	return func(src, dst tcpip.Address) stack.RouteDecision {
		dstIP := net.IP(dst.AsSlice())
		var srcIP net.IP
		if src.BitLen() != 0 {
			srcIP = net.IP(src.AsSlice())
		}

		// Branch 1: local mesh subnet. VIP is a conntrack transit address;
		// GIP, hostIP, EIP and fakeIP are local stack destinations.
		if cfg.LocalSubnet != nil && cfg.LocalSubnet.Contains(dstIP) {
			decision := stack.RouteDecision{
				EgressNIC:  1,
				LocalStack: dst != cfg.LocalVIP,
				Cacheable:  true,
			}
			// Module-level logging for RouteSelector
			util.LogModuleDebug("route", "[ROUTE-SELECTOR] dst=%s branch=1 localSubnet=%v localStack=%v vip=%v",
				dstIP, cfg.LocalSubnet, decision.LocalStack, dst == cfg.LocalVIP)
			return decision
		}
		// Defensive exact-match fallbacks (LocalSubnet nil case).
		if cfg.LocalGIP != (tcpip.Address{}) && dst == cfg.LocalGIP {
			return stack.RouteDecision{EgressNIC: 1, LocalStack: true, Cacheable: true}
		}
		if cfg.LocalVIP != (tcpip.Address{}) && dst == cfg.LocalVIP {
			return stack.RouteDecision{EgressNIC: 1, Cacheable: true}
		}
		if cfg.IsFakeIP != nil && cfg.IsFakeIP(dstIP) {
			return stack.RouteDecision{EgressNIC: 1, LocalStack: true, Cacheable: true}
		}

		// Branches 2 & 3: SelectRoute covers both mesh and non-mesh advertised.
		if cfg.SelectRoute != nil {
			if r, ok := cfg.SelectRoute(srcIP, dstIP); ok {
				// Check if this is a local delivery (locally-owned advertised route)
				if r.LocalStack {
					decision := stack.RouteDecision{
						EgressNIC:  1,
						LocalStack: true,
						Cacheable:  true,
					}
					util.LogModuleDebug("route", "[ROUTE-SELECTOR] dst=%s branch=local_advertised localStack=true", dstIP)
					return decision
				}
				// Otherwise, it's a forwarding decision (branch 2 or 3)
				if r.LinkNIC != 0 {
					var egressEIP tcpip.Address
					if r.NeedIPIP && r.EgressEIP != nil {
						egressEIP = tcpip.AddrFrom4Slice(r.EgressEIP)
					}
					inner := InnerBudgetForPath(r.LegMTU)
					if r.InnerMTU != 0 {
						inner = r.InnerMTU
					}
					decision := stack.RouteDecision{
						EgressNIC: r.LinkNIC,
						NeedIPIP:  r.NeedIPIP,
						EgressEIP: egressEIP,
						// Any LinkNIC egress is on the mesh overlay, IPIP or
						// not: the route must carry the inner budget so UDP/ICMP
						// (and anything not covered by MSS) never reaches a
						// LinkNIC larger than the overlay MTU (branch 2 would
						// otherwise fall back to the 1600 LinkNIC MTU).
						MeshEgress: true,
						// Per-path inner budget from the declared leg MTUs.
						// 0 (undeclared path) leaves fork's global 1400 intact.
						InnerMTU: inner,
						// 环路-4: never cache forwarding decisions. NextHopLink is
						// dynamic in both branches (Dijkstra best path), and the
						// cache has no TTL — a cached stale NIC outlives route
						// recomputes. Local delivery above stays cacheable.
						Cacheable: false,
					}
					// Module-level logging for RouteSelector
					branch := 2
					if r.NeedIPIP {
						branch = 3
					}
					util.LogModuleDebug("route", "[ROUTE-SELECTOR] dst=%s branch=%d egressNIC=%d needIPIP=%v egressEIP=%v localStack=%v cacheable=%v",
						dstIP, branch, decision.EgressNIC, decision.NeedIPIP, decision.EgressEIP, decision.LocalStack, decision.Cacheable)
					return decision
				}
			}
		}

		// Branch 4a (D27): the destination is an assigned mesh subnet but no
		// route matched — the link is down or the topology has not converged.
		// Drop it explicitly (counted) instead of delivering it to the local
		// stack: local delivery would feed the TCP forwarder, which dials the
		// same mesh destination again through MeshDial and self-amplifies into
		// an unbounded relay loop. The upper layer retries once routing recovers.
		if cfg.IsMeshSubnet != nil && cfg.IsMeshSubnet(dstIP) {
			if cfg.OnMeshUnreachable != nil {
				cfg.OnMeshUnreachable(dstIP)
			}
			util.LogModuleDebug("route", "[ROUTE-SELECTOR] dst=%s branch=4a mesh_unreachable (drop)", dstIP)
			return stack.RouteDecision{
				Drop:      true,
				Cacheable: false,
			}
		}

		// Branch 4: unknown destinations are local proxy entries. Conntrack
		// returns carry OutputNICName and bypass this branch in the receive path.
		return stack.RouteDecision{
			EgressNIC:  1,
			LocalStack: true,
			Cacheable:  true,
		}
	}
}

// CalculateVIP calculates the VIP for a given subnet (subnet + 1).
// (CalculateEIP lives in ipip.go; reserved addresses spec:
//
//	.0 network, .1 VIP, .2 hostIP, .3 GIP, .4 EIP.)
func CalculateVIP(subnet *net.IPNet) net.IP {
	if subnet == nil {
		return nil
	}
	ip4 := subnet.IP.To4()
	if ip4 == nil {
		return nil
	}
	vip := make(net.IP, 4)
	copy(vip, ip4)
	vip[3] = vip[3] + 1
	return vip
}
