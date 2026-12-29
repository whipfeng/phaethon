package mesh

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"phaethon/config"
	"phaethon/db"
	"phaethon/e2e"
	"phaethon/identity"
	"phaethon/util"

	"gvisor.dev/gvisor/pkg/tcpip"
)

const (
	MeshDomainSuffix = "phn"

	// ownLSAVersionBucket persists each node's last issued LSA version, so an
	// origin's version stays monotonic across restarts and clock steps.
	ownLSAVersionBucket = "mesh_lsa_version"
)

func NodeDomain(nodeID string) string {
	return nodeID + "." + MeshDomainSuffix
}

func ParseNodeDomain(domain string) string {
	domain = strings.ToLower(domain)
	suffix := "." + MeshDomainSuffix
	if !strings.HasSuffix(domain, suffix) {
		return ""
	}
	return strings.TrimSuffix(domain, suffix)
}

func tcpSYNInfo(packet []byte) (net.IP, net.IP, uint16, bool) {
	if len(packet) < 40 || packet[0]>>4 != 4 || packet[9] != 6 {
		return nil, nil, 0, false
	}
	headerLen := int(packet[0]&0x0f) * 4
	if headerLen < 20 || len(packet) < headerLen+14 {
		return nil, nil, 0, false
	}
	flags := packet[headerLen+13]
	if flags&0x02 == 0 || flags&0x10 != 0 {
		return nil, nil, 0, false
	}
	return net.IP(packet[12:16]), net.IP(packet[16:20]), uint16(packet[headerLen+2])<<8 | uint16(packet[headerLen+3]), true
}

func dnsPacketInfo(packet []byte) (net.IP, net.IP, uint16, bool) {
	if len(packet) < 28 || packet[0]>>4 != 4 || packet[9] != 17 {
		return nil, nil, 0, false
	}
	headerLen := int(packet[0]&0x0f) * 4
	if headerLen < 20 || len(packet) < headerLen+8 {
		return nil, nil, 0, false
	}
	dstPort := uint16(packet[headerLen+2])<<8 | uint16(packet[headerLen+3])
	if dstPort != 53 {
		return nil, nil, 0, false
	}
	return net.IP(packet[12:16]), net.IP(packet[16:20]), dstPort, true
}

// PeerSender sends data directly to a connected peer.
type PeerSender interface {
	Send(data []byte) error
	SendGossip(data []byte)
	// SendGossipPull 按对端摘要请求缺失的 LSA（设计 §7 LSR）：payload 为
	// []LSADigest 的 JSON；对端以 SendGossip 回送最新版本。
	SendGossipPull(data []byte)
	// SendLinkSignal 发送 per-link FSM 信令帧（gossip v2 拆帧，FrameLinkSignal）：
	// payload 为 GossipInfo 信令子集 JSON（UDP/MESH/LaneAck 字段）。R1/§3.2/§3.3
	// 契约的载体——"必须注入"收敛到这一条信令路径。
	SendLinkSignal(data []byte)
	// SupportsIdentity 报告对端是否声明 identity 能力（identity/ 已部署）。
	// 双方都具备时进入"强制验签"语义：无签名 LSA 拒绝（设计 §10 步二）。
	SupportsIdentity() bool
	GetNodeID() string
	GetProxyName() string    // proxy name (active peers only, empty for passive)
	GetLocalSeq() uint16     // local sequence number (link identity key, for gossip advertisement)
	GetRemoteSeq() uint16    // remote sequence number (for gossip advertisement)
	GetFriendlyName() string // friendly name (proxy name, for display only)
	HasProxy() bool          // true if this is an active (outbound) connection
	GetLinkNIC() *LinkNIC    // direct LinkNIC held by this link (design §5.6)
	// GetLegMTU returns the underlay path MTU declared for this link's
	// outbound direction (0 = undeclared). Passive links always report 0.
	GetLegMTU() uint16
	// GetConfirmedPMTU returns the DPLPMTUD-confirmed path MTU for this link's
	// outbound UDP leg (0 = not confirmed / probing inactive). Combined with
	// GetLegMTU by LinkNIC.LegMTU into the effective budget.
	GetConfirmedPMTU() uint16
	// GossipFields returns this link's UDP leg negotiation fields (udp/udpPort)
	// for gossip injection. Every gossip build path must inject them — a gossip
	// without these fields reads as "not advertising" on the peer and tears
	// down negotiation (design §3 实现修订 R1).
	GossipFields() (bool, int)
	// LaneAckFields returns this link's LaneAck gating fields for gossip
	// injection — same per-link contract as GossipFields (§3.2): declarations
	// always, rx/gauge content gated by the peer's own want declarations.
	LaneAckFields() (capable, wantTx, wantGauge bool, rx []GossipLaneRx, gauge int)
	// MeshCapable reports whether this link's base session accepts the X-L
	// POST/GET MESH data leg (only a BIND base can). Every gossip build path
	// must inject it (htunnel design §3.3): a gossip without the bit reads as
	// "not advertising" and drives the peer's leg FSM back to backoff.
	MeshCapable() bool
}

// ErrPeerStopped is returned by a peer's Send when the peer has been
// stopped. This is a consumer-owned contract: the p2p layer returns this
// exact sentinel, and mesh matches it with errors.Is (never string match).
var ErrPeerStopped = errors.New("peer stopped")

// P2PTransport abstracts the P2P layer for mesh packet delivery.
type P2PTransport interface {
	BroadcastMeshGossip(data []byte) error
	SendMeshGossipTo(peerNodeID string, data []byte) error
	SendMeshGossipToAll(data []byte)
	ListMeshPeerIDs() []string
	SetMeshInfo(nodeID, vip string)
	StopPeerByProxyName(proxyName string)
	StopPeerByNodeSeq(nodeID string, seq uint16)
	GetLinkQualityStats(nodeID string) (srtt, rto, jitter time.Duration, lossRate float64, sampleCount int)
	GetLinkQualityStatsByProxy(proxyName string) (srtt, rto, jitter time.Duration, lossRate float64, sampleCount int)
	GetLinkQualityStatsByNodeSeq(nodeID string, seq uint16) (srtt, rto, jitter time.Duration, lossRate float64, sampleCount int)
	GetLinkQualityStatsWithSampleByNodeSeq(nodeID string, seq uint16) (srtt, rto, jitter time.Duration, lossRate float64, sampleCount int, last time.Duration)
	GetLinkCapacityByNodeSeq(nodeID string, seq uint16) (uint64, bool)
	GetCarrierStatsByNodeSeq(nodeID string, seq uint16) (segs, retrans uint64, ok bool)
	GetLinkConsecutiveLostByNodeSeq(nodeID string, seq uint16) int
	GetEgressStatsByNodeSeq(nodeID string, seq uint16) (dropRate, sojournMs float64, ok bool)
	GetChannelDropStats() (peerStats map[string]struct {
		DataDrops      uint64
		ControlChDrops uint64
		ReadDrops      uint64
		LaneDrops      uint64
		PrimaryDrops   uint64
		BudgetDrops    uint64
		DataQueueDrops uint64
	}, meshInboundDrops uint64)
}

// MeshPeerInfo describes a connected mesh peer.
type MeshPeerInfo struct {
	NodeID      string    `json:"nodeId"`
	LinkKey     string    `json:"linkKey"`  // stable link identity: activeNodeID:activeSeq
	LocalSeq    uint16    `json:"localSeq"` // local sequence number (for quality lookup)
	Subnet      string    `json:"subnet"`
	Direct      bool      `json:"direct"`
	LastSeen    time.Time `json:"lastSeen"`
	SRTT        float64   `json:"srtt,omitempty"`        // smoothed RTT in milliseconds
	Jitter      float64   `json:"jitter,omitempty"`      // RTT jitter in milliseconds
	SampleCount int       `json:"sampleCount,omitempty"` // number of RTT samples
	LossRate    float64   `json:"lossRate,omitempty"`    // loss rate (0.0-1.0)
}

// PeerWithHop pairs a peer sender with the handshake marker it carried
// (0 = sender's own LSA, 1 = relayed). It is not a distance.
type PeerWithHop struct {
	Peer PeerSender
	Hop  int
}

// RouteKind separates an address actually assigned to a node (mesh subnet)
// from a prefix a node advertises for egress. Routing branches on this and
// never on whether a prefix happens to fall inside a configured pool: node
// subnets are planned arbitrarily and need not share one network.
type RouteKind uint8

const (
	RouteKindAdvertised RouteKind = iota // node-advertised egress prefix
	RouteKindMeshSubnet                  // a node's assigned mesh subnet
)

// MeshRoute represents a route to a network prefix.
// Entries contains the egress nodes that own/advertise this route (unified static+dynamic).
// Next hop is looked up from topology when sending, not stored here.
type MeshRoute struct {
	Prefix  *net.IPNet
	Kind    RouteKind
	Entries []RouteEntry // unified entries with nodeID + source tag
}

// RouteSource indicates the origin of a route entry.
type RouteSource string

const (
	RouteSourceStatic  RouteSource = "static"
	RouteSourceDynamic RouteSource = "dynamic"
)

// RouteEntry represents a single egress node for a route, with source tracking.
type RouteEntry struct {
	NodeID string
	Source RouteSource
}

// canonicalCIDR parses a CIDR string and returns its canonical network form
// ("192.0.2.12/24" → "192.0.2.0/24"). Route identity is the network, not
// the textual form the operator typed: when two owners advertise the same
// network through slightly different strings, both copies must collapse into a
// single route with two entries. Otherwise the route slice carries two
// same-prefix MeshRoutes whose first-match order depends on map iteration, so
// the data plane flips egress owners between recomputes and the admin trie
// (last insert wins) shows only one owner.
func canonicalCIDR(cidr string) (*net.IPNet, string, bool) {
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, "", false
	}
	return ipNet, ipNet.String(), true
}

// canonicalizeCIDRs returns canonical, de-duplicated CIDR strings, dropping
// invalid entries.
func canonicalizeCIDRs(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, c := range in {
		_, canon, ok := canonicalCIDR(c)
		if !ok || seen[canon] {
			continue
		}
		seen[canon] = true
		out = append(out, canon)
	}
	return out
}

// dedupeRouteEntries collapses entries for the same owner (static wins over
// dynamic) and drops empty node IDs.
func dedupeRouteEntries(entries []RouteEntry) []RouteEntry {
	out := make([]RouteEntry, 0, len(entries))
	idx := make(map[string]int, len(entries))
	for _, e := range entries {
		if e.NodeID == "" {
			continue
		}
		if i, ok := idx[e.NodeID]; ok {
			if e.Source == RouteSourceStatic {
				out[i].Source = RouteSourceStatic
			}
			continue
		}
		idx[e.NodeID] = len(out)
		out = append(out, e)
	}
	return out
}

// selectionKey is the sticky/rendezvous key: the target (prefix IP or domain)
// plus the client source for the IPIP branch. A struct key keeps the two
// dimensions separate instead of concatenating them into one string.
type selectionKey struct {
	Src    string
	Target string
}

func makeSelectionKey(src net.IP, target string) selectionKey {
	k := selectionKey{Target: target}
	if src != nil {
		k.Src = src.String()
	}
	return k
}

// selectEgressNodeID selects the best egress nodeID from a list of route entries.
// Algorithm (shared with domain routes via decideOwner):
//  1. Static entries win outright; dynamic entries only participate when no
//     static entry is usable.
//  2. Sticky: a cached selection for (src, routeKey) is reused while its owner
//     stays available and its cost is within ownerStickyKeepRatio of the best
//     candidate. Selections made under an older topology generation are only
//     dropped after the target has been idle for stickyRebalanceGrace.
//  3. Cost tier: dynamic owners more than ownerCostTierRatio worse than the
//     best path are standby; within the tier a weighted rendezvous (capacity/
//     cost, with a conservative prior for unknown capacity) spreads owners.
//
// routeKey is the route identity (canonical CIDR prefix), so every destination
// IP under an advertised prefix from the same client sticks to one owner.
// src is the pre-SNAT client source; nil only for display lookups.
//
// No online filter here: entries come from the unified route table which is
// recomputed on topology changes, so an owner present in Entries is reachable
// via topology (possibly multi-hop). isNodeOnline only knows direct peers and
// would wrongly drop topology-advertised owners.
func (m *MeshManager) selectEgressNodeID(src net.IP, routeKey string, entries []RouteEntry) string {
	if len(entries) == 0 {
		return ""
	}

	// D17: static entries win outright — dynamic selection only runs when no
	// static entry is usable. Previously the static/dynamic split was used only
	// as a sort order, and the hash below could still pick a dynamic owner.
	staticEntries := make([]RouteEntry, 0, len(entries))
	dynamicEntries := make([]RouteEntry, 0, len(entries))
	for _, e := range entries {
		if e.NodeID == m.nodeID { // Skip self: own prefixes never reach here, but be safe.
			continue
		}
		if e.Source == RouteSourceStatic {
			staticEntries = append(staticEntries, e)
		} else {
			dynamicEntries = append(dynamicEntries, e)
		}
	}
	available := staticEntries
	if len(available) == 0 {
		available = dynamicEntries
	}
	if len(available) == 0 {
		return ""
	}

	return m.decideOwner(src, routeKey, available, "IP route")
}

// decideOwner runs the shared owner election for both prefix and domain
// routes: sticky (with hysteresis) → cost tier → weighted rendezvous.
// available is the usable entry set (static exclusivity already applied).
// target is the route identity: canonical CIDR for prefix routes, matched
// suffix for domain routes — never a single destination IP or full qname.
func (m *MeshManager) decideOwner(src net.IP, target string, available []RouteEntry, kind string) string {
	if len(available) == 0 {
		return ""
	}
	cands := m.ownerCandidates(available)
	bestCost := bestOwnerCost(cands)

	key := makeSelectionKey(src, target)
	gen := m.routeGen.Load()
	if cachedNodeID, ok := m.sticky.Get(key, gen, stickyRebalanceGrace); ok {
		found := false
		for _, c := range cands {
			if c.nodeID != cachedNodeID {
				continue
			}
			found = true
			// Hysteresis: keep the active owner while it stays inside the keep
			// band so cost jitter around the add threshold cannot flap a live
			// flow between owners.
			if c.cost <= bestCost*ownerStickyKeepRatio {
				util.LogModuleDebug("mesh", "[MESH] sticky %s: %s src=%v → %s (cached)", kind, target, src, cachedNodeID)
				return cachedNodeID
			}
			util.LogModuleDebug("mesh", "[MESH] sticky %s: %s src=%v → %s outside keep band, re-selecting", kind, target, src, cachedNodeID)
			break
		}
		if !found {
			util.LogModuleDebug("mesh", "[MESH] sticky %s: %s src=%v → %s no longer available, re-selecting", kind, target, src, cachedNodeID)
		}
	}

	tier := ownerCostTier(cands, bestCost)
	selectedNodeID := m.pickWeightedCandidates(key, tier)
	m.sticky.Put(key, selectedNodeID, gen)
	util.LogModuleDebug("mesh", "[MESH] sticky %s: %s src=%v → %s (new selection)", kind, target, src, selectedNodeID)
	return selectedNodeID
}

// Owner-election tuning (2026-12-28).
const (
	// ownerCostTierRatio limits primary owners to paths within 25% of the
	// cheapest candidate's cost. A 2x slower path is failover-only instead of
	// keeping a permanent linear share.
	ownerCostTierRatio = 1.25
	// ownerStickyKeepRatio is the hysteresis band for an already-selected
	// owner: keep it while its cost stays within 50% of the current best, so
	// jitter around the add threshold does not flap live flows.
	ownerStickyKeepRatio = 1.5
	// ownerUnknownCapacityPrior weights an unmeasured owner as if it had 25%
	// of the best measured capacity when at least one candidate is measured:
	// bounded exploration instead of a full 1/cost share with zero evidence.
	ownerUnknownCapacityPrior = 0.25
)

// ownerCandidate is a usable owner with the path metrics that drive the
// election.
type ownerCandidate struct {
	nodeID string
	cost   float64
	capBps uint64
}

// ownerCandidates resolves each entry's path cost and bottleneck capacity
// from the current route table, deterministically sorted by NodeID so the
// hash→choice mapping never depends on gossip arrival or entry order.
func (m *MeshManager) ownerCandidates(available []RouteEntry) []ownerCandidate {
	rt := m.getRouteTable()
	cands := make([]ownerCandidate, 0, len(available))
	for _, e := range available {
		c := ownerCandidate{nodeID: e.NodeID, cost: 1.0}
		if rt != nil {
			if p, ok := rt.bestPaths[e.NodeID]; ok {
				if p.Cost > 0 {
					c.cost = p.Cost
				}
				c.capBps = p.CapacityBps
			}
		}
		cands = append(cands, c)
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].nodeID < cands[j].nodeID })
	return cands
}

func bestOwnerCost(cands []ownerCandidate) float64 {
	best := cands[0].cost
	for _, c := range cands[1:] {
		if c.cost < best {
			best = c.cost
		}
	}
	return best
}

// ownerCostTier keeps owners whose path cost is within ownerCostTierRatio of
// the cheapest candidate. Cost (latency/loss) decides primary eligibility;
// capacity only redistributes traffic inside this tier, so a much slower path
// stays a standby instead of receiving a permanent linear share.
func ownerCostTier(cands []ownerCandidate, bestCost float64) []ownerCandidate {
	limit := bestCost * ownerCostTierRatio
	tier := make([]ownerCandidate, 0, len(cands))
	for _, c := range cands {
		if c.cost <= limit {
			tier = append(tier, c)
		}
	}
	if len(tier) == 0 {
		tier = cands
	}
	return tier
}

// pickWeightedOwner selects among available owners via cost tiering followed
// by weighted rendezvous hashing. Kept as the entry point for tests and the
// display path; production selection goes through decideOwner (sticky +
// hysteresis).
func (m *MeshManager) pickWeightedOwner(key selectionKey, available []RouteEntry) string {
	if len(available) == 1 {
		return available[0].NodeID
	}
	cands := m.ownerCandidates(available)
	return m.pickWeightedCandidates(key, ownerCostTier(cands, bestOwnerCost(cands)))
}

// pickWeightedCandidates picks an owner from the already cost-tiered
// candidates by weighted rendezvous hashing: each candidate gets score
// effCost·ln(u), u = hash(src, target, owner), where
// effCost = cost · bestCapacity / capacity (P ∝ capacity/cost).
//
// Capacity only redistributes weight inside the cost tier; it never promotes
// an owner out of tier and never enters SPF link cost. An owner with unknown
// capacity is weighted with ownerUnknownCapacityPrior of the best measured
// capacity when any candidate is measured, otherwise plain 1/cost.
func (m *MeshManager) pickWeightedCandidates(key selectionKey, cands []ownerCandidate) string {
	if len(cands) == 0 {
		return ""
	}
	if len(cands) == 1 {
		return cands[0].nodeID
	}
	var bestCap uint64
	for _, c := range cands {
		if c.capBps > bestCap {
			bestCap = c.capBps
		}
	}
	bestScore := math.Inf(-1)
	bestNodeID := cands[0].nodeID
	for _, c := range cands {
		effCost := c.cost
		if bestCap > 0 {
			capEff := float64(c.capBps)
			if capEff == 0 {
				capEff = float64(bestCap) * ownerUnknownCapacityPrior
			}
			effCost = c.cost * float64(bestCap) / capEff
		}
		score := effCost * math.Log(unitHash(key.Src, key.Target, c.nodeID))
		if score > bestScore {
			bestScore = score
			bestNodeID = c.nodeID
		}
	}
	return bestNodeID
}

// unitHash maps its parts deterministically into (0, 1].
func unitHash(parts ...string) float64 {
	h := fnv.New64a()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return (float64(h.Sum64()>>11) + 1) / float64(uint64(1)<<53)
}

// MeshManager coordinates mesh overlay networking.
type MeshManager struct {
	mu             sync.RWMutex
	nodeID         string
	vip            net.IP
	subnet         *net.IPNet
	subnetStr      string
	domainSuffixes []string
	advertise      []string
	topology       *Topology
	netstack       *Netstack // Direct netstack reference for NIC operations
	p2p            P2PTransport
	dataDir        string // for state file persistence

	network         *net.IPNet // overall mesh network (e.g., 100.0.0.0/8)
	subnetPrefixLen int        // per-node subnet prefix length (e.g., 16 for /16)

	// routeTable holds routes and domain tries, accessed atomically for lock-free reads.
	// Writes create a new routeTable and Store() it atomically.
	routeTable atomic.Value  // stores *routeTable
	routeGen   atomic.Uint64 // source of routeTable.gen

	DNSAllocator func(domain string) (net.IP, error)

	closeCh  chan struct{}
	stopOnce sync.Once
	workers  sync.WaitGroup

	// Dual-channel design for performance isolation:
	// criticalCh: blocking queue for critical operations (register/unregister/gossip processing)
	// normalCh: non-blocking queue for non-critical operations (config update/tick/broadcast)
	criticalCh chan meshEvent
	normalCh   chan meshEvent

	// topologySnapshot holds a copy of topology.peers for lock-free reads by gossipWorker.
	// Updated atomically by criticalWorker after modifying topology.peers.
	topologySnapshot atomic.Value // stores *TopologySnapshot

	// Own link-state advertisement version. Each node is the sole producer of
	// its own LSA; the version is seeded from the wall clock and bumped on
	// every issuance so a restart cannot move it backwards past peers' prune
	// floors. The last issued value is persisted, because a peer that pruned
	// the old incarnation keeps its version as a floor — a wall-clock-only
	// seed would be rejected forever if the clock stepped backwards (VM
	// snapshot restore, RTC-less device, NTP correction).
	ownLSAMu     sync.Mutex
	ownLSAVer    uint64
	ownLSALoaded bool
	// lastOwnLSA 上一份自身 LSA 内容 + 上次 bump 时间（gossip v2 G1，OSPF
	// refresh 语义）：内容变化立即 bump；内容未变每 refreshInterval 周期性
	// 重 originate（版本 bump）以刷新全网 LastSeen。中继重发的同版本副本
	// 绝不刷新 LastSeen（反重写不变量）。
	lastOwnLSA *GossipClaimedSubnet
	lastBumpAt time.Time
	// gossipIntervalSeconds LSDB 兜底全量周期（G2）；TTL = max(45s, 3×refresh)。
	gossipIntervalSeconds int
	// 重复身份检测（只读告警）：另一个实例用同一身份签发的 self-origin LSA，
	// 版本高于本机签发过的任何版本且能用本机公钥验签。只计数/告警，绝不影响转发。
	dupIdentityDetections atomic.Uint64
	dupIdentityLastNano   atomic.Int64
	// incRev 是上一次增量洪泛已广播到的 LSDB 水位（gossip 增量 Phase 1）。
	// 事件/周期洪泛只发送 ChangedSince(incRev) + 自身 LSA；bootstrap 与
	// 未声明 gossip-incremental-v1 的对端仍收全量。
	incRev atomic.Uint64

	// DNS hijacker and Fake-IP pool (mesh DNS service)
	dnsHijacker *DNSHijacker
	fakeIPPool  *FakeIPPool

	// IPIP tunnel for static policy routing
	ipipTunnel *IPIPTunnel

	// Route change callback for netstack integration
	onRouteChange        func()
	staticRoutes         []config.MeshStaticRoute
	staticDomainSuffixes []config.MeshStaticDomainSuffix

	// Link quality tracking
	qualityTracker *PeerQualityTracker

	// U-turn loop detection (Phase C): count of transit frames whose target's
	// best nextHop is the frame's source — a forwarding loop smoking gun.
	// uturnDropCount is the subset actually suppressed (split horizon) instead
	// of bounced back. Both are exposed via GetStatus; logs are rate-limited.
	uturnCount     uint64
	uturnDropCount uint64
	uturnLogMu     sync.Mutex
	lastUturnLog   time.Time

	// Transit fast path: frames whose destination belongs to another mesh
	// node are forwarded straight to the Dijkstra next hop's P2P session
	// instead of being injected into gVisor (which dominated relay CPU).
	transitFastPath atomic.Uint64
	// transitMTUBypass counts frames the fast path refused because they
	// exceeded the next hop's declared leg budget. They fall back to netstack
	// (plain inner) or are decapsulated and re-injected (IPIP outer) so the
	// inner is fragmented within budget. Non-zero means the narrow-path
	// fallback is doing work; it should stay 0 on fully wide paths.
	transitMTUBypass atomic.Uint64
	// transitIpipReframe counts over-budget IPIP outer frames that the gate
	// decapsulated and re-injected as inner packets (the outer must never be
	// IP-fragmented). A subset of transitMTUBypass.
	transitIpipReframe atomic.Uint64

	// Stall-monitor D counters: host-facing inbound frames (see stall_monitor.go).
	stallDVIP  atomic.Uint64 // dst == local VIP (.1): returns of host-originated traffic
	stallDIPIP atomic.Uint64 // IPIP outer dst == local EIP (.4): exit-node returns

	// Bounded sticky node selection cache (target → nodeID). Ensures stable
	// routing until the node becomes unavailable; the LRU bound prevents
	// unbounded growth from scans/large domain sets.
	sticky *stickyLRU

	// TCP keepalive settings for mesh connections
	tcpKeepalive *config.MeshTCPKeepalive

	// OnPeerRegistered is called when a new peer is registered (for package sync)
	OnPeerRegistered func(nodeID string)

	// E2E data plane (docs/plans/e2e-data-plane-design.md). Mode is owned by
	// MeshConfig.e2e-mode in the database; required is atomic so the admin API
	// can hot-switch required↔optional without restarting the node.
	e2eEnabled  atomic.Bool
	e2eRequired atomic.Bool
	e2eMgr      *e2e.Manager
	e2eStore    *e2e.Store

	e2eSealed       atomic.Uint64
	e2eOpened       atomic.Uint64
	e2eSealFallback atomic.Uint64
	e2eSealDrop     atomic.Uint64
	e2eOpenFail     atomic.Uint64
	e2eRehandshake  atomic.Uint64

	// Plaintext bootstrap frames (E2E envelope without AEAD) used for the
	// handshake control flow when the peer advertises the capability.
	e2ePlaintextSent     atomic.Uint64
	e2ePlaintextOpened   atomic.Uint64
	e2ePlaintextRejected atomic.Uint64
	// e2ePlaintextSession is a per-process pseudo session index used only to
	// demultiplex plaintext fragments in the reassembler; it has no key meaning.
	e2ePlaintextSession uint32
	e2ePlaintextPN      atomic.Uint64

	// Session warm-up: keepalive frames refresh both sides' lastUsed and expose
	// peer restarts; throttled sweeps run after route-table updates.
	e2eKeepalives    atomic.Uint64
	e2eKeepaliveMu   sync.Mutex
	e2eKeepaliveLast time.Time

	// Recent small packets per peer, replayed with the new session after a
	// recovery handshake (peer restarted and lost its keys).
	e2eRecentMu   sync.Mutex
	e2eRecent     map[string][]recentE2EPacket
	e2eReplayed   atomic.Uint64
	e2eRecoverMu  sync.Mutex
	e2eRecovering map[string]time.Time

	// Recovery handshakes triggered by unknown session indexes are throttled
	// per peer (see recoverUnknownSession).
	e2eRehandMu   sync.Mutex
	e2eRehandLast map[string]time.Time

	e2eFragID  atomic.Uint32
	e2eReasmMu sync.Mutex
	e2eReasm   map[string]*e2e.Reassembler
}

// nodeInfo stores information about a discovered node (from its LSA).
type nodeInfo struct {
	subnet *net.IPNet
}

// routeTable is an immutable snapshot of routing state, swapped atomically.
type routeTable struct {
	gen            uint64                    // monotonic rebuild counter; sticky selections from an older gen are eligible for re-hash
	routes         []MeshRoute               // sorted by prefix length (longest first); kept alongside routeTrie for snapshot/logging
	routeTrie      *routeTrie                // IP prefix trie for O(log R) lookup
	domainTrie     *NodeTrie                 // unified domain routes (static + dynamic merged)
	nodeMap        map[string]*nodeInfo      // nodeID → info
	bestPaths      map[string]dijkstraResult // Dijkstra-computed best paths: nodeID -> (nextHop, cost)
	subnetOwner    map[[4]byte]string        // masked subnet (4-byte network addr) → nodeID, for u-turn detection (Phase C)
	nextHopSenders map[string]PeerSender     // nodeID → first direct P2P sender (transit fast path)
}

// TopologySnapshot is an immutable copy of topology.peers for lock-free reads.
type TopologySnapshot struct {
	peers []*PeerInfo
}

// getRouteTable returns the current route table (lock-free).
func (m *MeshManager) getRouteTable() *routeTable {
	p := m.routeTable.Load()
	if p == nil {
		return nil
	}
	return p.(*routeTable)
}

func NewMeshManager(nodeID string, vip net.IP, additionalVIPs []net.IP, subnet *net.IPNet, subnetStr string, domainSuffixes []string, advertise []string, network *net.IPNet, subnetPrefixLen int) *MeshManager {
	m := &MeshManager{
		nodeID:          nodeID,
		vip:             vip.To4(),
		subnet:          subnet,
		subnetStr:       subnetStr,
		domainSuffixes:  domainSuffixes,
		advertise:       canonicalizeCIDRs(advertise),
		topology:        NewTopology(nodeID),
		network:         network,
		subnetPrefixLen: subnetPrefixLen,
		closeCh:         make(chan struct{}),
		criticalCh:      make(chan meshEvent, 256),  // blocking queue for critical ops
		normalCh:        make(chan meshEvent, 1024), // non-blocking queue for non-critical ops
		sticky:          newStickyLRU(stickyLRUMax),
	}
	// Initialize routeTable with empty routes
	m.routeTable.Store(&routeTable{
		gen:        m.routeGen.Add(1),
		routes:     make([]MeshRoute, 0),
		domainTrie: NewNodeTrie(),
		nodeMap:    make(map[string]*nodeInfo),
	})

	// Create Fake-IP pool from node subnet (skip first 10: .0=network, .1=VIP, .2=hostIP, .3=GIP, .4=EIP, .5-.9=future)
	m.fakeIPPool = NewFakeIPPoolWithSubnet(subnet, 9)

	// Load persistent FakeIP mappings from database
	m.fakeIPPool.LoadFromDB()

	// Create DNS hijacker (netstack binding deferred to BindNetstack)
	// tunAddr and dnsAddr will be set when binding to netstack
	m.dnsHijacker = NewDNSHijacker(nil, m.fakeIPPool, tcpip.Address{}, tcpip.Address{})
	m.dnsHijacker.SetDomainResolver(m.ResolveDomainSubnet)
	// nodeID.phn 直接解析为控制台 LIP（subnet+9），不分配 fakeIP。
	m.dnsHijacker.SetConsoleResolver(m.resolveConsoleDomain)

	// Create IPIP tunnel and allocate EIP from subnet
	m.ipipTunnel = NewIPIPTunnel()
	if eip := CalculateEIP(subnet); eip != nil {
		m.ipipTunnel.SetLocalEIP(eip)
		util.LogModuleInfo("mesh", "[MESH] Allocated EIP %s from subnet %s", eip, subnet)
	}

	// Create link quality tracker
	m.qualityTracker = NewPeerQualityTracker()

	return m
}

// GetDNSHijacker returns the DNS hijacker for TUN engine binding.
func (m *MeshManager) GetDNSHijacker() *DNSHijacker {
	return m.dnsHijacker
}

// GetFakeIPPool returns the Fake-IP pool for external use.
func (m *MeshManager) GetFakeIPPool() *FakeIPPool {
	return m.fakeIPPool
}

// GetIPIPTunnel returns the IPIP tunnel handler for static policy routing.
func (m *MeshManager) GetIPIPTunnel() *IPIPTunnel {
	return m.ipipTunnel
}

// SendRawPacket sends a raw IP packet via the mesh network.
// This is used by IPIP transit forwarding at the frame layer (HandleMeshFrame).
func (m *MeshManager) SendRawPacket(data []byte) error {
	if len(data) < 20 {
		return fmt.Errorf("packet too short: %d bytes", len(data))
	}

	// Extract destination IP from the packet
	var dstIP net.IP
	version := data[0] >> 4
	if version == 4 {
		dstIP = net.IP(data[16:20])
	} else {
		return fmt.Errorf("unsupported IP version: %d", version)
	}

	// Find the route for the destination
	nextHops := m.findNextHops(dstIP)
	if len(nextHops) == 0 {
		return fmt.Errorf("no next hops for %s", dstIP)
	}

	// Select the best peer
	candidatePeers := m.selectBestPeers(nextHops, dstIP)
	if len(candidatePeers) == 0 {
		return fmt.Errorf("no candidate peers for %s", dstIP)
	}

	// Try to send via each candidate peer
	for _, peer := range candidatePeers {
		if err := peer.Send(data); err == nil {
			return nil
		}
	}

	return fmt.Errorf("failed to send packet via any peer")
}

// SetStaticRoutes updates the static IPIP routes from config and schedules an
// immediate route-table recompute so console edits take effect without waiting
// for the next topology event.
func (m *MeshManager) SetStaticRoutes(staticRoutes []config.MeshStaticRoute, staticDomainSuffixes []config.MeshStaticDomainSuffix) {
	m.mu.Lock()
	m.staticRoutes = staticRoutes
	m.staticDomainSuffixes = staticDomainSuffixes
	m.mu.Unlock()
	util.LogModuleInfo("mesh", "[MESH] Updated static routes: %d IP routes, %d domain suffixes", len(staticRoutes), len(staticDomainSuffixes))
	select {
	case m.criticalCh <- meshEvent{kind: recomputeRoute}:
	default:
		util.LogModuleWarn("mesh", "[MESH] criticalCh full, dropping static-route recompute")
	}
}

// CheckStaticRoute checks if a destination IP matches any static IPIP route.
// Returns (nodeIDs, true) if matched, (nil, false) otherwise.
func (m *MeshManager) CheckStaticRoute(dstIP net.IP) ([]string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.ipipTunnel == nil {
		return nil, false
	}
	// Special logging for 8.8.8.0/24 range (our test destination)
	if len(dstIP) >= 4 && dstIP[0] == 8 && dstIP[1] == 8 && dstIP[2] == 8 {
		util.LogModuleDebug("mesh", "[IPIP] CheckStaticRoute for 8.8.8.x: dst=%s, routes=%d", dstIP, len(m.staticRoutes))
	}
	return m.ipipTunnel.MatchStaticRoute(dstIP, m.staticRoutes)
}

// CheckStaticDomainSuffix checks if a domain matches any static domain suffix route.
// Returns (nodeIDs, true) if matched, (nil, false) otherwise.
func (m *MeshManager) CheckStaticDomainSuffix(domain string) ([]string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.ipipTunnel == nil {
		return nil, false
	}
	return m.ipipTunnel.MatchStaticDomainSuffix(domain, m.staticDomainSuffixes)
}

// SetDataDir sets the data directory for state file persistence.
func (m *MeshManager) SetDataDir(dataDir string) {
	m.dataDir = dataDir
}

// PeerAuthorized reports whether the current CA-signed roster authorizes the
// node certificate (nodeID, fingerprint). Optional/no-roster semantics follow
// the topology: optional allows, required fails closed.
func (m *MeshManager) PeerAuthorized(nodeID, fingerprint string) bool {
	if m == nil || m.topology == nil {
		return false
	}
	return m.topology.PeerAuthorized(nodeID, fingerprint)
}

// SetIdentityRequired 设置 required 模式（设计 §10 步三）：无签名/无法验签的
// 拓扑 LSA 一律拒绝。admin 配置切换可热生效。
func (m *MeshManager) SetIdentityRequired(required bool) {
	m.topology.SetIdentityRequired(required)
	util.LogModuleInfo("mesh", "identity mode: %s", map[bool]string{true: "required", false: "optional"}[required])
	if required {
		select {
		case m.criticalCh <- meshEvent{kind: recomputeRoute}:
		default:
		}
		m.TriggerGossip()
	}
}

// SetPolicyRequired 设置授权策略的 required 模式：策略缺失或无条目时拒绝
// 拓扑 LSA。optional 下仍是“有策略就执行、无条目不放行路由”。热生效。
func (m *MeshManager) SetPolicyRequired(required bool) {
	m.topology.SetPolicyRequired(required)
	util.LogModuleInfo("mesh", "policy mode: %s", map[bool]string{true: "required", false: "optional"}[required])
	if m.topology.ReconcileLSAsWithPolicy() {
		db.BumpRuntimeVersion("mesh")
	}
	select {
	case m.criticalCh <- meshEvent{kind: recomputeRoute}:
	default:
	}
	if required {
		m.TriggerGossip()
	}
}

// checkSubnetConflict checks whether our subnet collides with any other
// origin's subnet in the LSDB. If our nodeID loses the tie-break, re-select.
// Returns true if we re-selected.
func (m *MeshManager) checkSubnetConflict() bool {
	// required 模式下 policy 是 subnet 的唯一权威且保证全网唯一：重选会持久化
	// 一个与 policy 不一致的 subnet，重启时被 ResolveOwnSubnet 拒绝，节点反而
	// 起不来。真出现冲突按 policy 运维解决，不走自动重选。
	if m.topology.PolicyRequired() {
		return false
	}
	// 冲突检测的唯一来源是 LSDB（按 origin 的 topology LSA），不看任何单帧。
	myCanon := identity.CanonicalCIDR(m.subnetStr)
	usedSubnets := make(map[string]bool)
	conflict := false
	for _, l := range m.topology.GetLSAs() {
		if (l.Type != 0 && l.Type != LSATypeTopology) || l.Origin == "" || l.Origin == m.nodeID || l.Subnet == "" {
			continue
		}
		canon := identity.CanonicalCIDR(l.Subnet)
		if canon == "" {
			continue
		}
		if canon == myCanon {
			// Conflict! Larger nodeID wins; we re-select only if ours is smaller.
			if compareNodeIDs(m.nodeID, l.Origin) < 0 {
				conflict = true
			}
			continue
		}
		usedSubnets[canon] = true
	}
	if conflict {
		return m.reselectSubnet(usedSubnets)
	}
	return false
}

// reselectSubnet picks a new subnet that doesn't conflict, persists it to the
// database, then exits the process (exit 0) so the watchdog/supervisor restarts
// us with the new identity. Runtime state is never mutated — the new subnet
// only takes effect after restart (design §3.3).
func (m *MeshManager) reselectSubnet(usedSubnets map[string]bool) bool {
	// Mark our current subnet as used so we don't pick it again
	usedSubnets[m.subnetStr] = true

	newSubnetStr, err := AllocateSubnet(m.network, m.subnetPrefixLen, usedSubnets)
	if err != nil {
		util.LogModuleError("mesh", "[MESH] subnet conflict: failed to allocate new subnet: %v", err)
		return false
	}

	util.LogModuleInfo("mesh", "[MESH] subnet conflict: re-selected subnet to %s, exiting for restart (design §3.3)", newSubnetStr)

	// Persist to database (source of truth); watchdog will restart with new identity
	meshCfg, err := db.GetMeshConfig()
	if err != nil {
		util.LogModuleError("mesh", "[MESH] subnet conflict: failed to load mesh config for persist: %v", err)
		return false
	}
	meshCfg.Subnet = newSubnetStr
	if err := db.PutMeshConfig(meshCfg); err != nil {
		util.LogModuleError("mesh", "[MESH] subnet conflict: failed to persist new subnet %s: %v", newSubnetStr, err)
		return false
	}

	util.LogModuleInfo("mesh", "[MESH] subnet conflict: new subnet %s persisted, exiting (exit 0) for watchdog restart", newSubnetStr)
	os.Exit(0)
	return true
}

// compareNodeIDs compares two nodeID strings.
// Returns -1 if a < b, 0 if a == b, 1 if a > b.
// Conflict resolution: larger nodeID wins. Non-numeric strings (e.g. "vm")
// are compared lexicographically and naturally beat numeric strings in ASCII order,
// giving manually named nodes priority over auto-generated ones.
func compareNodeIDs(a, b string) int {
	aNum, aErr := strconv.ParseUint(a, 10, 64)
	bNum, bErr := strconv.ParseUint(b, 10, 64)
	if aErr != nil || bErr != nil {
		// Fall back to string comparison if not numeric
		if a < b {
			return -1
		} else if a > b {
			return 1
		}
		return 0
	}
	if aNum < bNum {
		return -1
	} else if aNum > bNum {
		return 1
	}
	return 0
}

func (m *MeshManager) GetVIP() net.IP {
	return m.vip
}

func (m *MeshManager) GetNodeID() string {
	return m.nodeID
}

// CloseCh returns the close channel for cleanup.
func (m *MeshManager) CloseCh() <-chan struct{} {
	return m.closeCh
}

func (m *MeshManager) GetAllVIPs() []net.IP {
	return []net.IP{m.vip}
}

func (m *MeshManager) GetSubnet() string {
	return m.subnetStr
}

func (m *MeshManager) GetNetwork() *net.IPNet {
	return m.network
}

// GetNodeSubnet 返回本节点自身 subnet（区别于 GetNetwork 的 mesh 大网）。
func (m *MeshManager) GetNodeSubnet() *net.IPNet {
	return m.subnet
}

// ChangeIdentity reports whether the requested node-id/subnet differs from the
// running identity. Identity changes never take effect at runtime — they are
// persisted by the caller (database) and only apply after restart (design §3.3).
// Returns true if a restart is required for the new identity to take effect.
func (m *MeshManager) ChangeIdentity(newNodeID, newSubnet string) bool {
	restartRequired := (newNodeID != "" && newNodeID != m.nodeID) ||
		(newSubnet != "" && newSubnet != m.subnetStr)
	if restartRequired {
		util.LogModuleInfo("mesh", "[MESH] identity change requires restart: nodeID=%s->%s subnet=%s->%s",
			m.nodeID, newNodeID, m.subnetStr, newSubnet)
	}
	return restartRequired
}

func (m *MeshManager) GetDomainSuffixes() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]string, len(m.domainSuffixes))
	copy(result, m.domainSuffixes)
	return result
}

// RouteTableRoutes returns the current route table's routes WITHOUT copying.
// The returned slice and its MeshRoute/Entries are immutable: the table is
// rebuilt and atomically swapped on topology change (D17). The data path calls
// this per packet, so it must not allocate.
func (m *MeshManager) RouteTableRoutes() []MeshRoute {
	rt := m.getRouteTable()
	if rt == nil {
		return nil
	}
	return rt.routes
}

// IsMeshSubnetAddress reports whether ip belongs to a subnet actually assigned
// to a node (self or any LSDB origin). This — not the configured network pool —
// is the mesh-internal test used by routing, so node subnets may be planned
// arbitrarily and need not share one network. The lookup is a lock-free
// longest-prefix walk over the immutable route snapshot.
func (m *MeshManager) IsMeshSubnetAddress(ip net.IP) bool {
	rt := m.getRouteTable()
	if rt == nil || ip == nil {
		return false
	}
	r := rt.routeTrie.lookupFast(ip)
	return r != nil && r.Kind == RouteKindMeshSubnet
}

// GetRouteTable returns the current mesh route table (exported for netstack integration).
func (m *MeshManager) GetRouteTable() *RouteTableSnapshot {
	rt := m.getRouteTable()
	if rt == nil {
		return nil
	}
	// Convert to snapshot for external use
	snapshot := &RouteTableSnapshot{
		Routes: make([]MeshRoute, len(rt.routes)),
	}
	copy(snapshot.Routes, rt.routes)
	return snapshot
}

// RouteTableSnapshot is a snapshot of the route table for external use.
type RouteTableSnapshot struct {
	Routes []MeshRoute
}

// SelectEgressNodeID selects the best egress node for an advertised (non-mesh)
// prefix that needs IPIP encapsulation and may have several owners. src is the
// client source; pass nil only when the source is genuinely unknown (locally
// generated traffic / display lookups). Mesh prefixes must not call this —
// they have a single owner by construction, see SelectMeshOwner.
func (m *MeshManager) SelectEgressNodeID(src net.IP, routeKey string, entries []RouteEntry) string {
	return m.selectEgressNodeID(src, routeKey, entries)
}

// SelectMeshOwner returns the owner of a mesh prefix. Mesh prefixes (each
// node's own subnet, propagated through claims) have exactly one owner by
// construction, so there is no election, no sticky and no source dimension:
// static entries win, otherwise the lexicographically first nodeID gives a
// deterministic result independent of gossip arrival order.
func (m *MeshManager) SelectMeshOwner(entries []RouteEntry) string {
	if len(entries) == 0 {
		return ""
	}
	var staticIDs, dynamicIDs []string
	for _, e := range entries {
		if e.NodeID == "" {
			continue
		}
		if e.Source == RouteSourceStatic {
			staticIDs = append(staticIDs, e.NodeID)
		} else {
			dynamicIDs = append(dynamicIDs, e.NodeID)
		}
	}
	if len(staticIDs) > 0 {
		sort.Strings(staticIDs)
		return staticIDs[0]
	}
	if len(dynamicIDs) == 0 {
		return ""
	}
	sort.Strings(dynamicIDs)
	return dynamicIDs[0]
}

// GetEIPForNode returns the EIP for a given node ID (exported).
func (m *MeshManager) GetEIPForNode(nodeID string) net.IP {
	return m.getEIPForNode(nodeID)
}

// NextHopNodeID returns the next-hop peer node ID toward the target node per
// the Dijkstra best path (design §5.2). For direct peers this is the peer
// itself. Returns "" when no path is known.
func (m *MeshManager) NextHopNodeID(targetNodeID string) string {
	rt := m.getRouteTable()
	if rt != nil {
		if path, ok := rt.bestPaths[targetNodeID]; ok && path.NextHop != "" {
			return path.NextHop
		}
	}
	// Topology not converged yet: a direct peer is its own next hop.
	for _, peer := range m.topology.GetAllPeers() {
		if peer.NodeID() == targetNodeID && peer.Sender != nil {
			return targetNodeID
		}
	}
	return ""
}

// NextHopLink returns the next-hop peer node ID and the LinkNIC for the first hop
// toward the target node per the Dijkstra best path. Returns ("", nil) when no
// path is known.
func (m *MeshManager) NextHopLink(targetNodeID string) (nextHopNodeID string, linkNIC *LinkNIC) {
	nextHopNodeID, linkNIC, _ = m.nextHopLinkBudget(targetNodeID)
	return nextHopNodeID, linkNIC
}

// nextHopLinkBudget is NextHopLink plus the path's minimum declared leg MTU
// (0 = unconstrained). Callers that fill a route decision use this variant so
// the first hop and its budget come from the same route-table snapshot.
func (m *MeshManager) nextHopLinkBudget(targetNodeID string) (nextHopNodeID string, linkNIC *LinkNIC, pathMTU uint16) {
	rt := m.getRouteTable()
	if rt != nil {
		if path, ok := rt.bestPaths[targetNodeID]; ok && path.NextHop != "" {
			// A path installed before its session ended still references the
			// old LinkNIC until the next recompute. Treat a closed link as
			// absent so packets fail fast instead of entering a dead transport,
			// then fall through to the live direct peer (reconnect case).
			if path.LinkNIC != nil && !path.LinkNIC.IsClosed() {
				return path.NextHop, path.LinkNIC, path.PathMTU
			}
		}
	}
	// Topology not converged yet: a direct peer is its own next hop.
	// Get the LinkNIC from netstack using the peer's linkKey.
	for _, peer := range m.topology.GetAllPeers() {
		if peer.NodeID() != targetNodeID || peer.Sender == nil {
			continue
		}
		if nic := peer.Sender.GetLinkNIC(); nic != nil && !nic.IsClosed() {
			return targetNodeID, nic, nic.LegMTU()
		}
	}
	return "", nil, 0
}

// ResolveNodeIDForIP finds the egress node for ip via the mesh route table
// (longest matching prefix, design §5.2). Returns "" when no prefix matches.
func (m *MeshManager) ResolveNodeIDForIP(ip net.IP) string {
	rt := m.GetRouteTable()
	if rt == nil {
		return ""
	}
	var best *MeshRoute
	bestOnes := -1
	for i := range rt.Routes {
		r := &rt.Routes[i]
		if r.Prefix.Contains(ip) {
			ones, _ := r.Prefix.Mask.Size()
			if best == nil || ones > bestOnes {
				best = r
				bestOnes = ones
			}
		}
	}
	if best == nil {
		return ""
	}
	return m.SelectEgressNodeID(nil, best.Prefix.String(), best.Entries)
}

// SetOnRouteChange sets a callback to be invoked when the route table changes.
func (m *MeshManager) SetOnRouteChange(callback func()) {
	m.onRouteChange = callback
}

// UpdateConfig hot-swaps domainSuffixes and advertise without restarting.
func (m *MeshManager) UpdateConfig(domainSuffixes, advertise []string) {
	m.mu.Lock()
	m.domainSuffixes = domainSuffixes
	m.advertise = canonicalizeCIDRs(advertise)
	m.mu.Unlock()
	select {
	case m.normalCh <- meshEvent{kind: configUpdate}:
	default:
		util.LogModuleWarn("mesh", "[MESH] normalCh full, dropping config update event")
	}
}

// TriggerGossip sends an immediate gossip broadcast.
func (m *MeshManager) TriggerGossip() {
	select {
	case m.normalCh <- meshEvent{kind: gossipBroadcast}:
	default:
		util.LogModuleWarn("mesh", "[MESH] normalCh full, dropping trigger gossip event")
	}
}

func (m *MeshManager) TopologyRef() *Topology {
	return m.topology
}

func (m *MeshManager) isLocalVIP(ip net.IP) bool {
	if m.vip == nil {
		return false
	}
	return ip.Equal(m.vip)
}

// GetVIPForNode returns the VIP for a given node ID from the topology.
// Public wrapper for getVIPForNode (used by RouteSelector).
func (m *MeshManager) GetVIPForNode(nodeID string) net.IP {
	return m.getVIPForNode(nodeID)
}

// getVIPForNode returns the VIP for a given node ID. The LSDB is the only
// authority: a node's address is derived from its own LSA, regardless of which
// frame (or which link) happened to arrive last.
func (m *MeshManager) getVIPForNode(nodeID string) net.IP {
	if nodeID == m.nodeID {
		return m.vip
	}
	return DeriveVIPFromSubnet(m.topology.SubnetForNode(nodeID))
}

// getSubnetForNode returns the subnet for a given node ID from the LSDB.
func (m *MeshManager) getSubnetForNode(nodeID string) *net.IPNet {
	if nodeID == m.nodeID {
		return m.subnet
	}
	return m.topology.SubnetForNode(nodeID)
}

// getEIPForNode calculates and returns the EIP for a given node ID.
// EIP is deterministically calculated from the node's subnet (last usable IP).
func (m *MeshManager) getEIPForNode(nodeID string) net.IP {
	subnet := m.getSubnetForNode(nodeID)
	if subnet == nil {
		return nil
	}
	return CalculateEIP(subnet)
}

// getHostIP returns the hostIP (.2) address for this node's subnet.
// hostIP is the TUN interface address on the OS side.
func (m *MeshManager) getHostIP() net.IP {
	if m.subnet == nil {
		return nil
	}
	baseIP := m.subnet.IP.To4()
	if baseIP == nil {
		return nil
	}
	return net.IP{baseIP[0], baseIP[1], baseIP[2], baseIP[3] + 2}
}

// getGIP returns the GIP (.3) address for this node's subnet.
// GIP is the DNS service address, delivered to gVisor netstack.
func (m *MeshManager) getGIP() net.IP {
	if m.subnet == nil {
		return nil
	}
	baseIP := m.subnet.IP.To4()
	if baseIP == nil {
		return nil
	}
	return net.IP{baseIP[0], baseIP[1], baseIP[2], baseIP[3] + 3}
}

// isLocalHostIP checks if the IP is the local hostIP (.2) address.
func (m *MeshManager) isLocalHostIP(ip net.IP) bool {
	hostIP := m.getHostIP()
	return hostIP != nil && ip.Equal(hostIP)
}

// isLocalGIP checks if the IP is the local GIP (.3) address.
func (m *MeshManager) isLocalGIP(ip net.IP) bool {
	gip := m.getGIP()
	return gip != nil && ip.Equal(gip)
}

// isLocalNetstackAddr checks if the IP is a local netstack address (GIP .3 or hostIP .2).
// These addresses are handled by the netstack internally via InjectInbound, not by mesh routing.
func (m *MeshManager) isLocalNetstackAddr(ip net.IP) bool {
	return m.isLocalHostIP(ip) || m.isLocalGIP(ip)
}

func (m *MeshManager) SetNetstack(ns *Netstack) {
	m.netstack = ns
	// Set TCP keepalive on netstack if available
	if ns != nil && m.tcpKeepalive != nil {
		ns.SetTCPKeepalive(m.tcpKeepalive)
	}
}

// SetTCPKeepalive sets the TCP keepalive settings for mesh connections.
func (m *MeshManager) SetTCPKeepalive(ka *config.MeshTCPKeepalive) {
	m.tcpKeepalive = ka
	// If netstack is already set, apply immediately
	if m.netstack != nil && ka != nil {
		m.netstack.SetTCPKeepalive(ka)
	}
}

var GlobalMeshManager *MeshManager

func (m *MeshManager) Start(ns *Netstack, p2p P2PTransport) {
	util.LogModuleInfo("mesh", "[MESH-START] ENTER: node=%s", m.nodeID)
	m.netstack = ns
	m.p2p = p2p
	// Set mesh info on P2P layer so hello messages include correct meshNodeId
	p2p.SetMeshInfo(m.nodeID, m.vip.String())
	util.LogModuleInfo("mesh", "[MESH-START] calling recomputeRoutes: node=%s", m.nodeID)
	m.recomputeRoutes()
	m.workers.Add(3)
	go func() { defer m.workers.Done(); m.criticalWorker() }()
	go func() { defer m.workers.Done(); m.gossipWorker() }()
	go func() { defer m.workers.Done(); m.qualityLoop() }()
	util.LogModuleInfo("mesh", "[MESH] started: nodeID=%s vip=%s subnet=%s subnetStr=%s", m.nodeID, m.vip, m.subnet, m.subnetStr)
}

func (m *MeshManager) Stop() {
	m.stopOnce.Do(func() {
		close(m.closeCh)
		m.workers.Wait()
	})
}

// ResolveDomainSubnet looks up a domain in the unified domain route trie.
// src is the DNS query source (the real client), used by the same source-aware
// owner selection as the prefix IPIP branch.
// Returns (subnet, needsFail):
//   - subnet != nil: matched a remote node, forward DNS query to that node
//   - subnet == nil && needsFail == false: local domain or no match, use local Fake-IP pool
func (m *MeshManager) ResolveDomainSubnet(src net.IP, domain string) (*net.IPNet, bool) {
	rt := m.getRouteTable()

	// Lookup in unified domain trie (contains both static and dynamic entries).
	// Normalise the query the same way NodeTrie does so suffix extraction and
	// the trie walk agree on case/trailing-dot handling.
	lookupDomain := strings.ToLower(strings.TrimSuffix(domain, "."))
	lookupDomain = strings.TrimPrefix(lookupDomain, ".")
	entries, matchLen := rt.domainTrie.Lookup(lookupDomain)
	if matchLen == 0 || len(entries) == 0 {
		// No match → use local pool
		return nil, false
	}

	util.LogModuleDebug("mesh", "[MESH] ResolveDomainSubnet(%s): match entries=%d len=%d", domain, len(entries), matchLen)
	for i, e := range entries {
		util.LogModuleDebug("mesh", "[MESH] ResolveDomainSubnet(%s): entry[%d] nodeID=%s source=%v", domain, i, e.NodeID, e.Source)
	}

	// Select target node (static priority + source-aware hash stability) using
	// the matched suffix as the route identity.
	suffix := matchedDomainSuffix(domain, matchLen)
	selectedNodeID := m.selectEgressNodeIDForDomain(src, suffix, entries)
	util.LogModuleDebug("mesh", "[MESH] ResolveDomainSubnet(%s): src=%v selectedNodeID=%s", domain, src, selectedNodeID)
	if selectedNodeID == "" {
		// All entries were for self → this is a local domain
		// Allocate from local Fake-IP pool
		util.LogModuleDebug("mesh", "[MESH] ResolveDomainSubnet(%s): local domain, use local pool", domain)
		return nil, false
	}

	// Look up node in nodeMap (should always exist if domain trie is consistent)
	nodeInfo := rt.nodeMap[selectedNodeID]
	if nodeInfo == nil || nodeInfo.subnet == nil {
		// This shouldn't happen if domain trie and nodeMap are in sync
		util.LogModuleWarn("mesh", "[MESH] ResolveDomainSubnet(%s): node %s not in nodeMap, inconsistent state", domain, selectedNodeID)
		return nil, false
	}

	// Local node → use local pool. Identity, not a nil sender, decides this:
	// indirect nodes also have no direct sender.
	if selectedNodeID == m.nodeID {
		util.LogModuleDebug("mesh", "[MESH] ResolveDomainSubnet(%s): node %s is local, use local pool", domain, selectedNodeID)
		return nil, false
	}

	util.LogModuleDebug("mesh", "[MESH] ResolveDomainSubnet(%s): forward to node %s subnet %s", domain, selectedNodeID, nodeInfo.subnet)
	return nodeInfo.subnet, false
}

// selectEgressNodeIDForDomain selects the best egress nodeID for domain routing.
// Uses the same algorithm as IP routing (decideOwner): static exclusivity,
// sticky with hysteresis and generation-bounded re-hash, cost tier, then
// weighted rendezvous. src is the DNS query source; suffix is the matched
// route identity (not the full qname), so subdomains of one advertised suffix
// from the same client stick to one owner. Domain trie entries are generated
// from topology, so if an entry exists, the node is reachable.
func (m *MeshManager) selectEgressNodeIDForDomain(src net.IP, suffix string, entries []RouteEntry) string {
	if len(entries) == 0 {
		return ""
	}

	// A suffix the local node serves always resolves locally: peer owners of
	// the same suffix are informational only. This keeps the local Fake-IP
	// pool path when several nodes declare the same suffix.
	var staticEntries, dynamicEntries []RouteEntry
	for _, e := range entries {
		if e.NodeID == m.nodeID {
			return ""
		}
		if e.Source == RouteSourceStatic {
			staticEntries = append(staticEntries, e)
		} else {
			dynamicEntries = append(dynamicEntries, e)
		}
	}

	// Static owners win outright, mirroring prefix routing.
	available := staticEntries
	if len(available) == 0 {
		available = dynamicEntries
	}
	if len(available) == 0 {
		return ""
	}

	// Selection key uses the matched suffix (route identity), so every host
	// under an advertised suffix from the same client sticks to one owner.
	return m.decideOwner(src, suffix, available, "domain route")
}

// matchedDomainSuffix extracts the longest advertised suffix matched by the
// domain trie (matchLen from NodeTrie.Lookup). Domain routes are keyed by this
// suffix rather than the full qname so subdomains of one advertised suffix do
// not scatter across owners.
func matchedDomainSuffix(domain string, matchLen int) string {
	d := strings.ToLower(strings.TrimSuffix(domain, "."))
	d = strings.TrimPrefix(d, ".")
	if matchLen <= 0 || matchLen > len(d) {
		return d
	}
	return d[len(d)-matchLen:]
}

// RegisterPeer is called when a P2P peer with mesh capability connects.
// Blocking send to criticalCh to ensure registration is never dropped.
func (m *MeshManager) RegisterPeer(sender PeerSender) {
	select {
	case m.criticalCh <- meshEvent{kind: peerRegister, sender: sender}:
	case <-m.closeCh:
	}
}

// UnregisterPeer is called when a P2P peer disconnects.
// Blocking send to criticalCh to ensure cleanup is never dropped.
func (m *MeshManager) UnregisterPeer(sender PeerSender) {
	select {
	case m.criticalCh <- meshEvent{kind: peerUnregister, sender: sender}:
	case <-m.closeCh:
	}
}

// HandleMeshFrame processes a raw IP packet received from a peer (design §4.5,
// §5.2):
//   - IPIP frames (proto=4): decapsulate when the outer dst is our EIP
//     (tunnel terminator); otherwise relay the outer frame toward the egress
//     node (tunnel transit) without touching the inner packet.
//   - All other frames: inject into the fromNode's Link NIC. The netstack then
//     decides local delivery (GIP/VIP/fakeIP), forwarding (NAT return, relay),
//     TTL decrement and ICMP generation — no manual 卡口 at the frame layer.
func (m *MeshManager) HandleMeshFrame(fromNodeID string, linkNIC *LinkNIC, frame []byte) {
	m.handleMeshFrame(fromNodeID, linkNIC, frame, nil)
}

// HandleMeshFrameOwned is the zero-copy entry point (D6): the caller hands
// over the frame buffer and a release callback that runs exactly once —
// either when the frame is dropped here or when gVisor releases the last
// reference to the injected packet.
func (m *MeshManager) HandleMeshFrameOwned(fromNodeID string, linkNIC *LinkNIC, frame []byte, release func()) {
	m.handleMeshFrame(fromNodeID, linkNIC, frame, release)
}

func (m *MeshManager) handleMeshFrame(fromNodeID string, linkNIC *LinkNIC, frame []byte, release func()) {
	if release == nil {
		release = func() {}
	}
	releaseOnce := sync.OnceFunc(release)
	util.LogModuleDebug("mesh", "[MESH] HandleMeshFrame called from %s: %d bytes", fromNodeID, len(frame))
	if len(frame) < 20 || frame[0]>>4 != 4 {
		util.LogModuleWarn("mesh", "[MESH] bad packet from %s: %d bytes", fromNodeID, len(frame))
		releaseOnce()
		return
	}

	// All packets (including IPIP) flow through Link NIC normally.
	// gVisor's ipip_protocol handler will decapsulate IPIP packets inside the stack
	// when the outer destination is our local EIP.
	dstIP := extractDstIP(frame)
	if dstIP == nil {
		util.LogModuleWarn("mesh", "[MESH] bad packet from %s: cannot extract dst IP", fromNodeID)
		releaseOnce()
		return
	}
	// Debug logs below build net.IP values per packet — gate everything on one
	// level check so the closed-debug hot path pays nothing (audit item 9).
	debugOn := util.GetModuleLogLevel("mesh") <= util.LogLevelDebug
	if debugOn && len(frame) >= 20 && frame[9] == 6 {
		srcIP := net.IP(frame[12:16])
		dstPort := uint16(frame[22])<<8 | uint16(frame[23])
		util.LogModuleDebug("mesh", "[MESH] recv TCP from %s: src=%s dst=%s:%d len=%d", fromNodeID, srcIP, dstIP, dstPort, len(frame))
	}
	// Log IPIP packets (proto=4) at INFO level for debugging
	if debugOn && len(frame) >= 20 && frame[9] == 4 {
		srcIP := net.IP(frame[12:16])
		util.LogModuleDebug("mesh", "[MESH] recv IPIP from %s: src=%s dst=%s proto=%d len=%d",
			fromNodeID, srcIP, dstIP, frame[9], len(frame))
	}

	// Phase C u-turn detection + split horizon (环路实锤 + 防环): for ANY
	// transit frame — the dst (VIP/hostIP/GIP/EIP/fakeIP alike) lives in the
	// target node's /16, so mask-and-lookup yields the owner. If our best
	// nextHop to that owner IS the frame's source, the sending neighbor already
	// handled this packet and handed it to us; forwarding it back forms a
	// two-node forwarding loop that only the outer TTL can kill (pure blackhole
	// plus amplification). So instead of forwarding unconditionally we drop it
	// at ingress and count the drop — standard split-horizon loop suppression.
	//
	// Exception: when fromNodeID IS the owner (target == fromNodeID) the frame
	// is addressed into the sender's own subnet, so handing it back is correct
	// delivery, not a loop; only suppress genuine loops where the owner is
	// neither us nor the sender.
	if dst4 := dstIP.To4(); dst4 != nil && m.subnet != nil {
		rt := m.getRouteTable()
		// Key is the 4-byte masked network address ([4]byte, zero-alloc);
		// built with the same encoding in rebuildRoutes (audit item 11).
		masked := dst4.Mask(m.subnet.Mask)
		if masked != nil {
			var skey [4]byte
			copy(skey[:], masked)
			if target, ok := rt.subnetOwner[skey]; ok && target != m.nodeID {
				if bp, ok2 := rt.bestPaths[target]; ok2 && bp.NextHop == fromNodeID {
					atomic.AddUint64(&m.uturnCount, 1)
					m.uturnLogMu.Lock()
					shouldLog := time.Since(m.lastUturnLog) > time.Minute
					if shouldLog {
						m.lastUturnLog = time.Now()
					}
					m.uturnLogMu.Unlock()
					if shouldLog {
						util.LogModuleWarn("mesh", "[MESH-U-TURN] loop suppressed: frame for target=%s arrived from %s which IS our best nextHop (src=%s dst=%s proto=%d TTL=%d); forwarding views inconsistent, dropping",
							target, fromNodeID, net.IP(frame[12:16]), dstIP, frame[9], frame[8])
					}
					// Owner == sender: bounce is correct delivery, keep forwarding.
					if target != fromNodeID {
						atomic.AddUint64(&m.uturnDropCount, 1)
						releaseOnce()
						return
					}
				}
			}
		}
	}
	if debugOn {
		util.LogModuleDebug("mesh", "[MESH] HandleMeshFrame from %s: src=%s dst=%s proto=%d TTL=%d len=%d",
			fromNodeID, net.IP(frame[12:16]), dstIP, frame[9], frame[8], len(frame))
	}

	// Transit fast path: the destination belongs to another mesh node, so this
	// frame only needs TTL/checksum handling and a re-enqueue toward the next
	// hop. Skipping gVisor removes the forwardUnicastPacket/FindRoute/
	// RouteSelector cost that dominated a relay node's CPU profile.
	if m.tryTransitFastPath(fromNodeID, linkNIC, dstIP, frame, releaseOnce) {
		return
	}

	// Stall-monitor D counters: only frames whose arrival must be followed by a
	// TUN write (B) — dst==VIP leaves NIC 1 directly; IPIP-to-EIP decapsulates
	// to local delivery whose reply writes TUN. In-stack service addresses
	// (GIP/hostIP/fakeIP) and transit frames are deliberately not counted.
	if m.vip != nil && dstIP.Equal(m.vip) {
		m.stallDVIP.Add(1)
	} else if m.subnet != nil && len(frame) >= 20 && frame[9] == 4 && dstIP.Equal(CalculateEIP(m.subnet)) {
		m.stallDIPIP.Add(1)
	}
	// Inject into the Link NIC provided by the P2P layer. Local delivery (GIP/VIP/fakeIP),
	// gateway forwarding (advertised prefixes → IPIP egress), mesh relay
	// (Link NIC → Link NIC), TTL and ICMP are all handled inside the netstack.
	if linkNIC == nil {
		util.LogModuleWarn("mesh", "[MESH] no linkNIC, dropping frame from %s (dst=%s)", fromNodeID, dstIP)
		releaseOnce()
		return
	}
	TraceForwarding("mesh_inject_start", frame, "fromNode=%s", fromNodeID)
	linkNIC.InjectInboundOwned(frame, releaseOnce)
	TraceForwarding("mesh_inject_ok", frame, "fromNode=%s", fromNodeID)
}

// tryTransitFastPath forwards a transit frame at the mesh layer: when the
// destination is inside another node's /16 and Dijkstra has a next hop (not
// the sender), decrement TTL, fix the IPv4 header checksum and enqueue the
// frame on that next hop's P2P session. Returns false whenever anything is
// unusual so the caller falls back to the full netstack path.
//
// The relay CPU profile showed ~50% of a transit node's samples inside
// forwardUnicastPacket/FindRoute/RouteSelector and PacketBuffer handling;
// transit packets need none of that, only TTL/checksum and re-enqueue.
func (m *MeshManager) tryTransitFastPath(fromNodeID string, linkNIC *LinkNIC, dstIP net.IP, frame []byte, release func()) bool {
	if m.subnet == nil || len(frame) < 20 {
		return false
	}
	dst4 := dstIP.To4()
	if dst4 == nil {
		return false
	}
	rt := m.getRouteTable()
	if rt == nil || len(rt.nextHopSenders) == 0 {
		return false
	}
	masked := dst4.Mask(m.subnet.Mask)
	if masked == nil {
		return false
	}
	var key [4]byte
	copy(key[:], masked)
	target, ok := rt.subnetOwner[key]
	if !ok || target == m.nodeID {
		return false // local delivery or unknown destination
	}
	bp, ok := rt.bestPaths[target]
	if !ok || bp.NextHop == "" || bp.NextHop == fromNodeID {
		return false // no route, or would bounce straight back
	}
	sender := rt.nextHopSenders[bp.NextHop]
	if sender == nil {
		return false
	}
	ihl := int(frame[0]&0x0f) * 4
	if frame[8] <= 1 || ihl < 20 || ihl > len(frame) {
		return false // let netstack emit ICMP / handle the odd header
	}

	// Per-path size gate (design §4.10.2): when the next hop's path declares a
	// narrow underlay budget, a frame whose inner exceeds that budget would
	// force the UDP leg to fragment the outer datagram — a PMTU blackhole on
	// the office line. Plain inner packets fall back to netstack, which
	// fragments them with the same RouteDecision.InnerMTU the source path
	// uses. IPIP outer frames must never be fragmented, so they are
	// decapsulated here and the inner is re-injected for identical treatment.
	// Per-path size gate (2026-12-02 修正): the constraint enforced here is the
	// NEXT HOP's outbound budget — a UDP leg's datagram limit. The previous
	// version keyed on the route-level PathMTU (baseline-padded to 1200), which
	// (a) also fired for TCP-tunnel next hops whose stream carries any frame
	// size, and (b) disagreed with the advertised MSS basis (1160 vs 1109), so
	// EVERY full-size transit segment fell back to netstack forwarding — bulk
	// throughput collapsed ~30-100x per extra hop (2026-12-02 edge-c 事故:
	// edge-a transitMTUBypass=56466).
	//
	// Each downstream forwarder enforces its own next hop's constraint in turn,
	// so checking only our outbound leg here is architecturally sufficient.
	nextHopBudget := uint16(0)
	if transitGateLegacy() {
		// A/B 测试开关（PHAETHON_TRANSIT_GATE_LEGACY=1）：复现 db35c487 之前的
		// 路径级基线行为，用于对照验证修复价值（预期满尺寸转发段落入 netstack
		// 慢速转发、transitMTUBypass 攀升）。
		if bp.PathMTU != 0 {
			nextHopBudget = bp.PathMTU
		}
	} else if nhLinkNIC := sender.GetLinkNIC(); nhLinkNIC != nil {
		nextHopBudget = nhLinkNIC.LegMTU() // 0 = TCP 隧道未声明 → 不限，直通
	}
	if nextHopBudget != 0 {
		innerLen := len(frame)
		if frame[9] == 4 {
			innerLen -= ihl // an IPIP outer wraps the real inner payload
		}
		if innerLen > int(InnerBudgetForPath(nextHopBudget)) {
			m.transitMTUBypass.Add(1)
			if frame[9] == 4 && linkNIC != nil {
				if inner, err := Decapsulate(frame); err == nil && len(inner) >= 20 {
					innerCopy := make([]byte, len(inner))
					copy(innerCopy, inner)
					m.transitIpipReframe.Add(1)
					release()
					linkNIC.InjectInboundOwned(innerCopy, func() {})
					return true
				}
			}
			return false // plain inner: let netstack fragment it per InnerMTU
		}
	}

	// peer.Send enqueues the slice asynchronously; the ingress buffer is
	// released on success, so hand over a private copy.
	out := make([]byte, len(frame))
	copy(out, frame)
	out[8]--
	out[10], out[11] = 0, 0
	cs := ipv4HeaderChecksum(out[:ihl])
	out[10] = byte(cs >> 8)
	out[11] = byte(cs)

	if err := sender.Send(out); err != nil {
		return false // fall back to netstack with the untouched original
	}
	m.transitFastPath.Add(1)
	release()
	return true
}

// ipv4HeaderChecksum computes the RFC 1071 one's-complement checksum of an
// IPv4 header (caller zeroes the checksum field first).
func ipv4HeaderChecksum(h []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(h); i += 2 {
		sum += uint32(h[i])<<8 | uint32(h[i+1])
	}
	if len(h)%2 == 1 {
		sum += uint32(h[len(h)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

// HandleTopologyGossip processes a gossip announcement from a peer.
// The payload was already validated and parsed by the p2p layer; the struct is
// forwarded by value so the pooled recv buffer can be reused immediately.
func (m *MeshManager) HandleTopologyGossip(sender PeerSender, info GossipInfo) {
	if sender.GetNodeID() == m.nodeID {
		return
	}
	// Gossip processing modifies topology, so it goes to criticalCh (blocking).
	// The closeCh case prevents a permanent block after Stop().
	select {
	case m.criticalCh <- meshEvent{kind: processGossip, sender: sender, gossip: info}:
	case <-m.closeCh:
	}
}

// policyStatus 暴露授权面观测值（epoch / 条目数 / required），供 /api/mesh。
func (m *MeshManager) policyStatus() map[string]interface{} {
	st := map[string]interface{}{"required": m.topology.PolicyRequired()}
	if pl := m.topology.GetPolicy(); pl != nil && pl.Policy != nil {
		st["epoch"] = pl.Policy.Epoch
		st["entries"] = len(pl.Policy.Entries)
	}
	return st
}

func (m *MeshManager) GetStatus() map[string]interface{} {
	rt := m.getRouteTable()
	routeCount := len(rt.routes)

	m.mu.RLock()
	domainSuffixes := make([]string, len(m.domainSuffixes))
	copy(domainSuffixes, m.domainSuffixes)
	advertise := make([]string, len(m.advertise))
	copy(advertise, m.advertise)
	m.mu.RUnlock()

	dupLastSeen := ""
	if ns := m.dupIdentityLastNano.Load(); ns > 0 {
		dupLastSeen = time.Unix(0, ns).Format(time.RFC3339)
	}

	return map[string]interface{}{
		"enabled":                     true,
		"nodeId":                      m.nodeID,
		"vip":                         m.vip.String(),
		"subnet":                      m.subnetStr,
		"domainSuffixes":              domainSuffixes,
		"advertise":                   advertise,
		"signatureCoverage":           m.topology.SignatureCoverage(),
		"caps":                        nodeCapabilities(),
		"duplicateIdentityDetections": m.dupIdentityDetections.Load(),
		"duplicateIdentityLastSeen":   dupLastSeen,
		"policy":                      m.policyStatus(),
		"routeCount":                  routeCount,
		"uturnCount":                  atomic.LoadUint64(&m.uturnCount),
		"uturnDropCount":              atomic.LoadUint64(&m.uturnDropCount),
		"transitFastPath":             m.transitFastPath.Load(),
		"transitMTUBypass":            m.transitMTUBypass.Load(),
		"transitIpipReframe":          m.transitIpipReframe.Load(),
		"e2e": map[string]interface{}{
			"enabled":           m.E2EEnabled(),
			"mode":              m.E2EMode(),
			"required":          m.E2ERequired(),
			"sealed":            m.e2eSealed.Load(),
			"opened":            m.e2eOpened.Load(),
			"sealFallback":      m.e2eSealFallback.Load(),
			"sealDrop":          m.e2eSealDrop.Load(),
			"openFail":          m.e2eOpenFail.Load(),
			"rehandshake":       m.e2eRehandshake.Load(),
			"keepalive":         m.e2eKeepalives.Load(),
			"replayed":          m.e2eReplayed.Load(),
			"plaintextSent":     m.e2ePlaintextSent.Load(),
			"plaintextOpened":   m.e2ePlaintextOpened.Load(),
			"plaintextRejected": m.e2ePlaintextRejected.Load(),
		},
	}
}

func (m *MeshManager) GetBestPaths() []map[string]interface{} {
	rt := m.getRouteTable()
	if rt == nil || len(rt.bestPaths) == 0 {
		return []map[string]interface{}{}
	}
	paths := make([]map[string]interface{}, 0, len(rt.bestPaths))
	for target, path := range rt.bestPaths {
		entry := map[string]interface{}{
			"target":       target,
			"nextHop":      path.NextHop,
			"cost":         path.Cost,
			"pathMTU":      path.PathMTU,
			"innerBudget":  InnerBudgetForPath(path.PathMTU),
			"bandwidthBps": path.CapacityBps,
		}
		if path.LinkNIC != nil {
			entry["linkNIC"] = int(path.LinkNIC.nicID)
		} else {
			entry["linkNIC"] = 0
		}
		paths = append(paths, entry)
	}
	return paths
}

func (m *MeshManager) GetTopology() map[string]interface{} {
	peers := m.topology.GetAllPeers()
	lsas := m.topology.GetLSAs()
	peerList := make([]map[string]interface{}, 0, len(peers))
	for _, p := range peers {
		nodeID := p.NodeID()
		// 邻接列表来自 PeerInfo；地址与 LSA 内容一律从 LSDB 派生，部分对账帧
		// 不会影响这里的展示。
		entry := map[string]interface{}{
			"nodeId":   nodeID,
			"subnet":   "",
			"lastSeen": p.LastSeen,
		}
		if sn := m.topology.SubnetForNode(nodeID); sn != nil {
			entry["subnet"] = sn.String()
		}
		if l := m.topology.GetLSA(nodeID); l != nil {
			if len(l.Domains) > 0 {
				suffixes := make([]PeerDomainSuffixEntry, 0, len(l.Domains))
				for _, s := range l.Domains {
					suffixes = append(suffixes, PeerDomainSuffixEntry{Suffix: s, NodeID: nodeID})
				}
				entry["domainSuffixes"] = suffixes
			}
			if len(l.Routes) > 0 {
				routeEntries := make([]map[string]interface{}, 0, len(l.Routes))
				for _, r := range l.Routes {
					if _, pn, err := net.ParseCIDR(r); err == nil {
						routeEntries = append(routeEntries, map[string]interface{}{
							"prefix": pn.String(),
							"nodeId": nodeID,
						})
					}
				}
				if len(routeEntries) > 0 {
					entry["routes"] = routeEntries
				}
			}
		}
		claimEntries := make([]map[string]interface{}, 0, len(lsas))
		for _, l := range lsas {
			if (l.Type != 0 && l.Type != LSATypeTopology) || l.Origin == "" || l.Origin == m.nodeID || l.subnetNet == nil {
				continue
			}
			hop := 1
			if l.Origin == nodeID {
				hop = 0
			}
			claim := map[string]interface{}{
				"subnet": l.Subnet,
				"nodeId": l.Origin,
				"hop":    hop,
			}
			if len(l.Caps) > 0 {
				claim["caps"] = l.Caps
			}
			claimEntries = append(claimEntries, claim)
		}
		if len(claimEntries) > 0 {
			entry["claimedSubnets"] = claimEntries
		}
		peerList = append(peerList, entry)
	}
	return map[string]interface{}{"peers": peerList}
}

// FullTopologyNode represents a node in the full topology.
type FullTopologyNode struct {
	NodeID string `json:"nodeId"`
	VIP    string `json:"vip"`
	Subnet string `json:"subnet"`
}

// FullTopologyEdge represents an edge in the full topology.
type FullTopologyEdge struct {
	From  string             `json:"from"`
	To    string             `json:"to"`
	Links []FullTopologyLink `json:"links,omitempty"` // multiple links between same nodes
}

// FullTopologyLink represents a single link with quality metrics.
type FullTopologyLink struct {
	LocalSeq     uint16  `json:"localSeq"`               // local sequence number
	RemoteSeq    uint16  `json:"remoteSeq"`              // remote sequence number
	FriendlyName string  `json:"friendlyName,omitempty"` // display name (proxy name)
	SRTT         float64 `json:"srtt,omitempty"`         // measured RTT in milliseconds (0 = no sample)
	LossRate     float64 `json:"lossRate,omitempty"`     // measured ACK loss rate (0.0-1.0)
	RetransRate  float64 `json:"retransRate,omitempty"`  // carrier TCP retransmission rate (0.0-1.0)
	Cost         float64 `json:"cost"`                   // path cost
	LegMTU       uint16  `json:"legMtu,omitempty"`       // declared underlay path MTU (0 = undeclared)
}

// GetFullTopology returns the complete network topology including all known nodes and edges.
func (m *MeshManager) GetFullTopology() map[string]interface{} {
	peers := m.topology.GetAllPeers()

	// Build node list: local node + all peers
	nodes := make([]FullTopologyNode, 0, len(peers)+1)

	// Add local node
	localVIP := ""
	if m.subnet != nil {
		vip := DeriveVIPFromSubnet(m.subnet)
		if vip != nil {
			localVIP = vip.String()
		}
	}
	nodes = append(nodes, FullTopologyNode{
		NodeID: m.nodeID,
		VIP:    localVIP,
		Subnet: m.subnetStr,
	})

	// Add peer nodes
	nodeSet := make(map[string]bool)
	nodeSet[m.nodeID] = true
	for _, p := range peers {
		peerID := p.NodeID()
		if nodeSet[peerID] {
			continue
		}
		nodeSet[peerID] = true
		peerVIP := ""
		peerSubnet := ""
		if sn := m.topology.SubnetForNode(peerID); sn != nil {
			peerSubnet = sn.String()
			if vip := DeriveVIPFromSubnet(sn); vip != nil {
				peerVIP = vip.String()
			}
		}
		nodes = append(nodes, FullTopologyNode{
			NodeID: peerID,
			VIP:    peerVIP,
			Subnet: peerSubnet,
		})
	}

	// Build edge list: only local peer connections (active P2P connections)
	edgeSet := make(map[string]*FullTopologyEdge)

	// Local direct peer connections - only add edges for peers with active Senders
	for _, p := range peers {
		peerID := p.NodeID()
		// A loopback/circular carrier must never surface as a self-edge.
		if peerID == m.nodeID {
			continue
		}
		// Only add edge if peer has an active Sender (indicating active P2P connection)
		if p.Sender != nil && peerID != "" {
			key := edgeKey(m.nodeID, peerID)

			// Get link info
			localSeq := p.Sender.GetLocalSeq()
			remoteSeq := p.Sender.GetRemoteSeq()
			friendlyName := p.Sender.GetFriendlyName()
			if friendlyName == "" {
				friendlyName = p.Sender.GetProxyName() // fallback
			}

			// Routing cost uses the full tracker state (including its prior); display
			// values use real measurements only so the prior is not shown as RTT.
			var srtt, lossRate, retransRate, cost float64
			var displaySRTT, displayLoss float64
			if m.qualityTracker != nil {
				quality := m.qualityTracker.Get(peerID, localSeq)
				avgRTT, loss, _ := quality.Stats()
				srtt = float64(avgRTT) / float64(time.Millisecond) // Preserve sub-millisecond precision
				lossRate = loss
				if measuredRTT, measuredLoss, ok := quality.DisplayStats(); ok {
					displaySRTT, displayLoss = quantizeDisplayQuality(measuredRTT, measuredLoss)
				}
				if r, ok := quality.RetransRate(); ok {
					retransRate = r
				}
				// Cost calculation: penalize high loss rates
				// Use same formula as gossiped links (line 1361-1367)
				if srtt > 0 && lossRate < 1.0 {
					cost = srtt / (1 - lossRate) // high loss → high cost
				} else if srtt > 0 {
					cost = 10000 // complete loss
				} else {
					cost = 1000 // no RTT data (e.g., high loss prevents ACK sampling)
				}
			} else {
				cost = 1000
			}

			link := FullTopologyLink{
				LocalSeq:     localSeq,
				RemoteSeq:    remoteSeq,
				FriendlyName: friendlyName,
				SRTT:         displaySRTT,
				LossRate:     displayLoss,
				RetransRate:  retransRate,
				Cost:         cost,
				LegMTU:       p.Sender.GetLegMTU(),
			}

			if edge, exists := edgeSet[key]; exists {
				// Add link to existing edge
				edge.Links = append(edge.Links, link)
			} else {
				// Create new edge with first link
				edgeSet[key] = &FullTopologyEdge{
					From:  m.nodeID,
					To:    peerID,
					Links: []FullTopologyLink{link},
				}
			}
		}
	}

	// Learned edges from the flooded link-state database. Each origin's LSA is
	// the authoritative, versioned statement of its direct links; an expired
	// LSA disappears from the graph together with the routes it backed.
	lsas := m.topology.GetLSAs()
	for _, lsa := range lsas {
		if lsa.Origin == "" || lsa.Origin == m.nodeID {
			continue
		}
		for _, neighbor := range lsa.Neighbors {
			// Drop self-edges learned from gossip (stale/looping carriers).
			if lsa.Origin == neighbor.NodeID {
				continue
			}
			key := edgeKey(lsa.Origin, neighbor.NodeID)

			// Convert GossipLink to FullTopologyLink
			var links []FullTopologyLink
			for _, gossipLink := range neighbor.Links {
				// 与 buildTopologyGraph 同款回退：量化 Cost 优先，旧节点原始
				// SRTT/loss 兜底。
				cost := 1000.0
				if gossipLink.Cost > 0 {
					cost = float64(gossipLink.Cost)
				} else if gossipLink.SRTT > 0 {
					cost = linkCost(gossipLink.SRTT, gossipLink.LossRate, gossipLink.RetransRate, gossipLink.DropRate, 1.0)
				}
				links = append(links, FullTopologyLink{
					LocalSeq:     gossipLink.LocalSeq,
					RemoteSeq:    gossipLink.RemoteSeq,
					FriendlyName: gossipLink.FriendlyName,
					SRTT:         gossipLink.SRTT,
					LossRate:     gossipLink.LossRate,
					RetransRate:  gossipLink.RetransRate,
					Cost:         cost,
					LegMTU:       gossipLink.LegMTU,
				})
			}

			if edge, exists := edgeSet[key]; exists {
				// Edge already exists (from local peers), add learned links
				// Deduplicate by seq pair
				for _, link := range links {
					linkExists := false
					for _, existingLink := range edge.Links {
						if existingLink.LocalSeq == link.LocalSeq && existingLink.RemoteSeq == link.RemoteSeq {
							linkExists = true
							break
						}
					}
					if !linkExists {
						edge.Links = append(edge.Links, link)
					}
				}
			} else {
				// Create new edge with learned links
				edgeSet[key] = &FullTopologyEdge{
					From:  lsa.Origin,
					To:    neighbor.NodeID,
					Links: links,
				}
			}
		}
	}

	// Ensure all nodes referenced in edges are included in the node list
	// This handles non-adjacent nodes learned via gossip
	for _, e := range edgeSet {
		for _, nodeID := range []string{e.From, e.To} {
			if !nodeSet[nodeID] {
				nodeSet[nodeID] = true
				// Find subnet info from the origin's LSA
				var vip, subnet string
				for _, lsa := range lsas {
					if lsa.Origin != nodeID || lsa.Subnet == "" {
						continue
					}
					_, ipNet, err := net.ParseCIDR(lsa.Subnet)
					if err != nil {
						continue
					}
					subnet = ipNet.String()
					if v := DeriveVIPFromSubnet(ipNet); v != nil {
						vip = v.String()
					}
					break
				}
				nodes = append(nodes, FullTopologyNode{
					NodeID: nodeID,
					VIP:    vip,
					Subnet: subnet,
				})
			}
		}
	}

	edges := make([]FullTopologyEdge, 0, len(edgeSet))
	for _, e := range edgeSet {
		edges = append(edges, *e)
	}

	return map[string]interface{}{
		"nodes": nodes,
		"edges": edges,
	}
}

// routeTreeNode is the admin-display tree shape shared by the domain and
// CIDR route trees: label is the local segment, full the complete suffix /
// prefix at that node, owners the nodes serving it (empty for aggregate
// path nodes that hold no route of their own).
func routeTreeNode(label, full string, owners []string) map[string]interface{} {
	return map[string]interface{}{
		"label":    label,
		"full":     full,
		"owners":   owners,
		"children": make([]map[string]interface{}, 0),
	}
}

// GetRouteTree exports the unified CIDR route table as a tree for admin
// display. The binary routeTrie is walked depth-first; parent/child nesting
// mirrors prefix containment, multiple owners of the same prefix (per-flow
// egress alternatives) are listed side by side, and intermediate path bits
// that hold no route surface as owner-less aggregate nodes. Display-only
// export — the data plane keeps using Lookup on the same trie.
func (m *MeshManager) GetRouteTree() []map[string]interface{} {
	rt := m.getRouteTable()

	var build func(n *routeTrieNode, buf []byte) map[string]interface{}
	build = func(n *routeTrieNode, buf []byte) map[string]interface{} {
		nonNil := 0
		for bit := 0; bit < 2; bit++ {
			if n.children[bit] != nil {
				nonNil++
			}
		}
		// Compress display: a route-less node with a single child carries no
		// information, so emit only the descendant that holds a route or a
		// branching point. Containment is preserved — the descendant's prefix
		// string still names its true position in the trie.
		if n.route == nil && nonNil == 1 {
			for bit := 0; bit < 2; bit++ {
				if n.children[bit] != nil {
					return build(n.children[bit], append(append([]byte{}, buf...), byte(bit)))
				}
			}
		}
		children := make([]map[string]interface{}, 0, 2)
		for bit := 0; bit < 2; bit++ {
			if n.children[bit] == nil {
				continue
			}
			cbuf := append(append([]byte{}, buf...), byte(bit))
			if emitted := build(n.children[bit], cbuf); emitted != nil {
				children = append(children, emitted)
			}
		}
		if n.route == nil && len(children) == 0 {
			return nil
		}
		ip := make(net.IP, 4)
		for i := 0; i < 4; i++ {
			var b byte
			for j := 0; j < 8; j++ {
				if pos := i*8 + j; pos < len(buf) && buf[pos] == 1 {
					b |= 1 << uint(7-j)
				}
			}
			ip[i] = b
		}
		full := ip.String() + "/" + strconv.Itoa(len(buf))
		owners := make([]string, 0)
		if n.route != nil {
			seen := make(map[string]bool)
			for _, e := range n.route.Entries {
				if e.NodeID != "" && !seen[e.NodeID] {
					seen[e.NodeID] = true
					owners = append(owners, e.NodeID)
				}
			}
			sort.Strings(owners)
		}
		sort.Slice(children, func(i, j int) bool {
			_, ci, _ := net.ParseCIDR(children[i]["full"].(string))
			_, cj, _ := net.ParseCIDR(children[j]["full"].(string))
			if ci == nil || cj == nil {
				return children[i]["full"].(string) < children[j]["full"].(string)
			}
			li, _ := ci.Mask.Size()
			lj, _ := cj.Mask.Size()
			if li != lj {
				return li < lj
			}
			return bytes.Compare(ci.IP, cj.IP) < 0
		})
		node := routeTreeNode(full, full, owners)
		node["children"] = children
		return node
	}

	forest := make([]map[string]interface{}, 0, 2)
	if root := build(rt.routeTrie.root, nil); root != nil {
		forest = append(forest, root)
	}
	return forest
}

// GetDomainRoutes exports the unified domain trie as a label tree for
// admin display: nesting mirrors suffix containment, and each node's owner
// list names every node serving that suffix (the data plane picks
// per-flow among them via selectEgressNodeIDForDomain). The local
// nodeID.phn entry is appended display-only — the trie itself deliberately
// has no self entry so data-plane resolution of the local domain is
// unchanged.
func (m *MeshManager) GetDomainRoutes() []map[string]interface{} {
	rt := m.getRouteTable()

	var build func(n *nodeTrieNode, revLabels []string) map[string]interface{}
	build = func(n *nodeTrieNode, revLabels []string) map[string]interface{} {
		labels := make([]string, len(revLabels))
		for i, l := range revLabels {
			labels[len(revLabels)-1-i] = l
		}
		owners := make([]string, 0, len(n.entries))
		seen := make(map[string]bool)
		for _, e := range n.entries {
			if e.NodeID != "" && !seen[e.NodeID] {
				seen[e.NodeID] = true
				owners = append(owners, e.NodeID)
			}
		}
		sort.Strings(owners)
		children := make([]map[string]interface{}, 0, len(n.children))
		for label, child := range n.children {
			children = append(children, build(child, append(revLabels, label)))
		}
		sort.Slice(children, func(i, j int) bool {
			return children[i]["full"].(string) < children[j]["full"].(string)
		})
		node := routeTreeNode(labels[0], strings.Join(labels, "."), owners)
		node["children"] = children
		return node
	}

	forest := make([]map[string]interface{}, 0, len(rt.domainTrie.root.children))
	for label, child := range rt.domainTrie.root.children {
		forest = append(forest, build(child, []string{label}))
	}
	if m.nodeID != "" && m.subnet != nil {
		// Reversed label order: forest roots are TLD labels.
		rev := splitLabels(m.nodeID + "." + MeshDomainSuffix)
		forest = ensureDomainTreeNode(forest, rev, "", m.nodeID)
	}
	sort.Slice(forest, func(i, j int) bool {
		return forest[i]["full"].(string) < forest[j]["full"].(string)
	})
	return forest
}

// ensureDomainTreeNode merges a display-only (suffix, owner) pair into a
// domain tree forest, creating path nodes as needed. labels are in trie
// order (TLD first); path is the parent suffix in normal dot order.
func ensureDomainTreeNode(nodes []map[string]interface{}, labels []string, path, owner string) []map[string]interface{} {
	label := labels[0]
	for _, c := range nodes {
		if c["label"] != label {
			continue
		}
		if len(labels) == 1 {
			owners, _ := c["owners"].([]string)
			for _, o := range owners {
				if o == owner {
					return nodes
				}
			}
			owners = append(owners, owner)
			sort.Strings(owners)
			c["owners"] = owners
			return nodes
		}
		children, _ := c["children"].([]map[string]interface{})
		c["children"] = ensureDomainTreeNode(children, labels[1:], c["full"].(string), owner)
		return nodes
	}
	full := label
	if path != "" {
		full = label + "." + path
	}
	node := routeTreeNode(label, full, []string{})
	if len(labels) == 1 {
		node["owners"] = []string{owner}
	} else {
		node["children"] = ensureDomainTreeNode(nil, labels[1:], full, owner)
	}
	return append(nodes, node)
}

func (m *MeshManager) GetPeers() []MeshPeerInfo {
	if m.p2p == nil {
		return nil
	}
	allPeers := m.topology.GetAllPeers()

	// Return all links (no deduplication by nodeID) - each link gets its own LinkNIC
	result := make([]MeshPeerInfo, 0, len(allPeers))
	for _, p := range allPeers {
		if p.Sender == nil {
			continue
		}
		nodeID := p.NodeID()
		if nodeID == "" {
			continue
		}

		// Construct linkKey: activeNodeID:proxyName
		// Active connection (outbound): local node is active, linkKey = localNodeID:localProxyName
		// Passive connection (inbound): remote node is active, linkKey = remoteNodeID:remoteProxyName
		var linkKey string
		if p.Sender.HasProxy() {
			// Active connection: we are the active end
			linkKey = fmt.Sprintf("%s:%s", m.nodeID, p.Sender.GetProxyName())
		} else {
			// Passive connection: remote is the active end
			// Use remote's friendly name (proxy name from hello), fallback to proxy name (which is address for passive)
			remoteProxyName := p.Sender.GetFriendlyName()
			if remoteProxyName == "" {
				remoteProxyName = p.Sender.GetProxyName()
			}
			linkKey = fmt.Sprintf("%s:%s", nodeID, remoteProxyName)
		}

		// Get RTT stats for this specific link (per-link, not per-node):
		// per-node lookups return a random link's stats when a node has
		// multiple links — map iteration order decides.
		localSeq := p.Sender.GetLocalSeq()
		avgRTT, lossRate, jitter := m.GetLinkQuality(nodeID, localSeq)
		_, _, _, _, sampleCount := m.p2p.GetLinkQualityStatsByNodeSeq(nodeID, localSeq)
		subnetStr := ""
		if sn := m.topology.SubnetForNode(nodeID); sn != nil {
			subnetStr = sn.String()
		}

		result = append(result, MeshPeerInfo{
			NodeID:      nodeID,
			LinkKey:     linkKey,
			LocalSeq:    localSeq,
			Direct:      true,
			Subnet:      subnetStr,
			LastSeen:    p.LastSeen,
			SRTT:        float64(avgRTT) / float64(time.Millisecond), // Preserve sub-millisecond precision
			Jitter:      jitter,
			SampleCount: sampleCount,
			LossRate:    lossRate,
		})
	}
	return result
}

func (m *MeshManager) ResolveMeshDomain(domain string) net.IP {
	nodeID := ParseNodeDomain(domain)
	if nodeID == "" {
		return nil
	}
	// nodeID 的地址唯一来源是 LSDB 中该 origin 自己的 LSA，与哪条链路/哪一帧
	// 最后到达无关。
	vip := DeriveVIPFromSubnet(m.getSubnetForNode(nodeID))
	if vip != nil {
		util.LogModuleDebug("mesh", "[MESH] DNS resolve: %s -> %s", domain, vip)
	}
	return vip
}

// subnetOverlapsOther 判断 origin 的 subnet 是否与另一个节点的授权 subnet
// 重叠（含相等、包含、被包含）。origin 自己排除。
func subnetOverlapsOther(origin, subnet string, authorized []SubnetOwner) (SubnetOwner, bool) {
	_, sn, err := net.ParseCIDR(subnet)
	if err != nil {
		return SubnetOwner{}, false
	}
	for _, s := range authorized {
		if strings.EqualFold(s.NodeID, origin) {
			continue
		}
		if cidrOverlap(sn, s.Subnet) {
			return s, true
		}
	}
	return SubnetOwner{}, false
}

// prefixOverlapsMeshSubnet 判断广告前缀是否会被误当成某个节点 subnet 的一部分。
// 标准最长前缀语义：等于或比节点 subnet 更具体的前缀会抢占它，必须拒绝；
// 严格超网（如 0.0.0.0/0、10.0.0.0/8 覆盖多个节点 subnet）允许，因为 LPM 仍
// 优先节点 subnet。节点 subnet 由人工规划，不要求落在同一个 network 池内。
func (m *MeshManager) prefixOverlapsMeshSubnet(origin, prefix string, authorized []SubnetOwner) (SubnetOwner, bool) {
	_, pn, err := net.ParseCIDR(prefix)
	if err != nil {
		return SubnetOwner{}, false
	}
	pOnes, pBits := pn.Mask.Size()
	if pBits != 32 {
		return SubnetOwner{}, false
	}
	for _, s := range authorized {
		if strings.EqualFold(s.NodeID, origin) || s.Subnet == nil {
			continue
		}
		if !cidrOverlap(pn, s.Subnet) {
			continue
		}
		sOnes, sBits := s.Subnet.Mask.Size()
		if sBits != 32 {
			continue
		}
		if pOnes >= sOnes {
			return s, true
		}
	}
	return SubnetOwner{}, false
}

func (m *MeshManager) recomputeRoutes() {
	// Take all snapshots under lock upfront to minimize lock holding time
	m.mu.RLock()
	advertise := make([]string, len(m.advertise))
	copy(advertise, m.advertise)
	domainSuffixes := make([]string, len(m.domainSuffixes))
	copy(domainSuffixes, m.domainSuffixes)
	staticRoutes := make([]config.MeshStaticRoute, len(m.staticRoutes))
	copy(staticRoutes, m.staticRoutes)
	staticDomainSuffixes := make([]config.MeshStaticDomainSuffix, len(m.staticDomainSuffixes))
	copy(staticDomainSuffixes, m.staticDomainSuffixes)
	m.mu.RUnlock()

	peers := m.topology.GetAllPeers()
	// Diagnostic: log peer count and peer IDs
	peerIDs := make([]string, 0, len(peers))
	for _, p := range peers {
		if p.Sender != nil {
			peerIDs = append(peerIDs, p.NodeID())
		}
	}
	util.LogModuleInfo("mesh", "[RECOMPUTE-ROUTES] node=%s peerCount=%d peers=%v", m.nodeID, len(peers), peerIDs)

	// Collect all owners per prefix (not just the best one).
	// ownPrefixes tracks prefixes owned by this node (no forwarding needed).
	type peerEntry struct {
		prefix *net.IPNet
		owner  string // LSA origin
		kind   RouteKind
	}
	allEntries := make(map[string][]peerEntry)
	ownPrefixes := make(map[string]bool)

	// Own subnet — this node owns it, no forwarding.
	_, ownSubnet, _ := net.ParseCIDR(m.subnetStr)
	if ownSubnet != nil {
		ownPrefixes[ownSubnet.String()] = true
	}

	// Own advertise routes — this node owns them, no forwarding.
	for _, r := range advertise {
		_, canon, ok := canonicalCIDR(r)
		if !ok {
			continue
		}
		ownPrefixes[canon] = true
	}

	// Non-mesh routes and mesh subnets come from the flooded link-state
	// database: each origin's LSA is the sole source of what that node owns,
	// so a partitioned owner disappears together with its LSA after LSATTL.
	lsas := m.topology.GetLSAs()
	authorized := m.topology.AuthorizedSubnets()
	for _, lsa := range lsas {
		if lsa.Origin == "" || lsa.Origin == m.nodeID {
			continue
		}
		// subnet 归属硬不变量：两个节点的 mesh 子网不得重叠。策略更新的
		// 短暂窗口内 LSA 可能仍在表里，这里再做一次防御性过滤。
		if other, conflict := subnetOverlapsOther(lsa.Origin, lsa.Subnet, authorized); conflict {
			m.topology.policyWarnOnce(lsa.Origin, "subnet-overlap",
				"node %s 的 subnet %s 与节点 %s 的 %s 重叠，忽略其全部路由",
				lsa.Origin, lsa.Subnet, other.NodeID, other.Subnet)
			continue
		}
		// 授权面：策略在场时，无条目或 subnet 不符的节点不产生任何路由
		// （拓扑可见性仍保留，便于发现“已连上但未授权”的节点）。
		policy, hasPolicy := m.topology.PolicyFor(lsa.Origin)
		if hasPolicy && (policy == nil || !policy.AllowsSubnet(lsa.Subnet)) {
			m.topology.policyWarnOnce(lsa.Origin, "subnet",
				"node %s 未被授权宣告 subnet %q，忽略其路由", lsa.Origin, lsa.Subnet)
			continue
		}
		for _, r := range lsa.Routes {
			if hasPolicy && !policy.AllowsPrefix(r) {
				m.topology.policyWarnOnce(lsa.Origin, "prefix",
					"dropping unauthorized prefix %s from %s", r, lsa.Origin)
				continue
			}
			// allowAny 也不能宣告落在 mesh 网络内、覆盖/重叠他人 subnet 的
			// prefix：那会抢占 mesh 直连前缀（branch 2 假设单 owner）。
			// 外部前缀（0.0.0.0/0、10/8 等）是 egress 路由，不受此限。
			if other, conflict := m.prefixOverlapsMeshSubnet(lsa.Origin, r, authorized); conflict {
				m.topology.policyWarnOnce(lsa.Origin, "prefix-overlap:"+r,
					"dropping prefix %s from %s: overlaps node %s subnet %s",
					r, lsa.Origin, other.NodeID, other.Subnet)
				continue
			}
			ipNet, canon, ok := canonicalCIDR(r)
			if !ok {
				continue
			}
			allEntries[canon] = append(allEntries[canon], peerEntry{ipNet, lsa.Origin, RouteKindAdvertised})
		}
		if lsa.Subnet == "" {
			continue
		}
		_, ipNet, err := net.ParseCIDR(lsa.Subnet)
		if err != nil {
			continue
		}
		key := ipNet.String()
		allEntries[key] = append(allEntries[key], peerEntry{ipNet, lsa.Origin, RouteKindMeshSubnet})
	}

	// Build MeshRoute slice: exclude own prefixes from peer routes.
	routes := make([]MeshRoute, 0, len(allEntries)+1+len(advertise))
	for prefixStr, entries := range allEntries {
		if ownPrefixes[prefixStr] {
			continue
		}
		// A prefix is mesh-internal only when it is some node's assigned subnet.
		// If both kinds ever collide (should be rejected by the overlap guard),
		// the mesh-subnet view wins so an advertisement can never shadow it.
		kind := RouteKindAdvertised
		for _, e := range entries {
			if e.kind == RouteKindMeshSubnet {
				kind = RouteKindMeshSubnet
				break
			}
		}
		// Build route entries (owner nodeIDs)
		ownerSet := make(map[string]bool, len(entries))
		routeEntries := make([]RouteEntry, 0, len(entries))
		for _, e := range entries {
			if e.kind != kind {
				continue
			}
			if e.owner != "" && !ownerSet[e.owner] {
				ownerSet[e.owner] = true
				routeEntries = append(routeEntries, RouteEntry{NodeID: e.owner, Source: RouteSourceDynamic})
			}
		}
		routes = append(routes, MeshRoute{
			Prefix:  entries[0].prefix,
			Kind:    kind,
			Entries: routeEntries,
		})
	}

	// Add own subnet as local route.
	if ownSubnet != nil {
		routes = append(routes, MeshRoute{
			Prefix:  ownSubnet,
			Kind:    RouteKindMeshSubnet,
			Entries: []RouteEntry{{NodeID: m.nodeID, Source: RouteSourceDynamic}},
		})
	}

	// Add advertise routes as local routes.
	for _, r := range advertise {
		ipNet, _, ok := canonicalCIDR(r)
		if !ok {
			continue
		}
		routes = append(routes, MeshRoute{
			Prefix:  ipNet,
			Kind:    RouteKindAdvertised,
			Entries: []RouteEntry{{NodeID: m.nodeID, Source: RouteSourceDynamic}},
		})
	}

	// Merge static routes into unified route table (using snapshot taken earlier)
	for _, staticRoute := range staticRoutes {
		if staticRoute.Disabled {
			continue
		}
		_, prefix, err := net.ParseCIDR(staticRoute.Prefix)
		if err != nil {
			continue
		}

		// Build static entries
		staticEntries := make([]RouteEntry, 0, len(staticRoute.NodeIDs))
		for _, nodeID := range staticRoute.NodeIDs {
			staticEntries = append(staticEntries, RouteEntry{NodeID: nodeID, Source: RouteSourceStatic})
		}

		// Check if there's already a dynamic route with the same prefix
		found := false
		for i := range routes {
			if routes[i].Prefix.String() == prefix.String() {
				// A mesh subnet's ownership is authoritative; static entries
				// must not turn it into a multi-owner egress route.
				if routes[i].Kind == RouteKindMeshSubnet {
					found = true
					break
				}
				// Merge: prepend static entries (static first)
				routes[i].Entries = append(staticEntries, routes[i].Entries...)
				found = true
				break
			}
		}

		if !found {
			// Add new route with static entries only
			routes = append(routes, MeshRoute{
				Prefix:  prefix,
				Kind:    RouteKindAdvertised,
				Entries: staticEntries,
			})
		}
	}

	// Consolidate: exactly one MeshRoute per canonical prefix, with every
	// owner merged into its Entries. Sources that can produce duplicates:
	// the same network typed in different textual forms, own-advertise vs
	// static config, and gossip copies arriving via several peers. Keeping
	// duplicates would make first-match (map/sort order) pick an arbitrary
	// copy and the admin trie keep only the last insert's owners.
	merged := make(map[string]*MeshRoute, len(routes))
	order := make([]string, 0, len(routes))
	for i := range routes {
		key := routes[i].Prefix.String()
		r := routes[i]
		if existing, ok := merged[key]; ok {
			// A node subnet always wins over an advertised copy of the same
			// prefix: the assigned address is authoritative, and the overlap
			// guard already rejects equal/more-specific advertisements.
			if existing.Kind == RouteKindMeshSubnet && r.Kind == RouteKindAdvertised {
				continue
			}
			if existing.Kind == RouteKindAdvertised && r.Kind == RouteKindMeshSubnet {
				existing.Kind = RouteKindMeshSubnet
				existing.Entries = dedupeRouteEntries(r.Entries)
				continue
			}
			existing.Entries = dedupeRouteEntries(append(existing.Entries, r.Entries...))
			continue
		}
		r.Entries = dedupeRouteEntries(r.Entries)
		merged[key] = &r
		order = append(order, key)
	}
	dedupedRoutes := make([]MeshRoute, 0, len(merged))
	for _, key := range order {
		dedupedRoutes = append(dedupedRoutes, *merged[key])
	}
	routes = dedupedRoutes

	// Sort routes by prefix length (longest first) for longest-match lookup.
	sort.Slice(routes, func(i, j int) bool {
		lenI, _ := routes[i].Prefix.Mask.Size()
		lenJ, _ := routes[j].Prefix.Mask.Size()
		return lenI > lenJ
	})

	// Diagnostic: log route entries for mesh subnets
	for _, route := range routes {
		prefixStr := route.Prefix.String()
		// Log mesh subnets (100.x.0.0/16)
		if len(route.Entries) > 0 && prefixStr != "0.0.0.0/0" {
			entryStrs := make([]string, 0, len(route.Entries))
			for _, e := range route.Entries {
				entryStrs = append(entryStrs, e.NodeID)
			}
			util.LogModuleDebug("mesh", "[ROUTE-TABLE] prefix=%s entries=%v", prefixStr, entryStrs)
		}
	}

	// Build unified domain trie (static + dynamic merged)
	domainTrie := NewNodeTrie()

	// Add own domain suffixes (from config) as static
	for _, s := range domainSuffixes {
		domainTrie.Insert(s, m.nodeID, RouteSourceStatic) // own suffixes point to self
	}

	// Add static domain suffix routes (from config snapshot taken earlier) as static
	for _, suffixRoute := range staticDomainSuffixes {
		if suffixRoute.Disabled {
			continue
		}
		for _, nodeID := range suffixRoute.NodeIDs {
			domainTrie.Insert(suffixRoute.Suffix, nodeID, RouteSourceStatic)
		}
	}

	// Add every origin's domain suffixes from the link-state database as
	// dynamic — every owner of the same suffix is kept so the admin view and
	// per-flow election see all of them. A suffix the local node also declares
	// still resolves locally (see selectEgressNodeIDForDomain).
	for _, lsa := range lsas {
		if lsa.Origin == "" || lsa.Origin == m.nodeID {
			continue
		}
		if _, conflict := subnetOverlapsOther(lsa.Origin, lsa.Subnet, authorized); conflict {
			continue
		}
		policy, hasPolicy := m.topology.PolicyFor(lsa.Origin)
		if hasPolicy && (policy == nil || !policy.AllowsSubnet(lsa.Subnet)) {
			continue
		}
		for _, suffix := range lsa.Domains {
			if hasPolicy && !policy.AllowsDomain(suffix) {
				m.topology.policyWarnOnce(lsa.Origin, "domain",
					"dropping unauthorized domain suffix %s from %s", suffix, lsa.Origin)
				continue
			}
			domainTrie.Insert(suffix, lsa.Origin, RouteSourceDynamic)
		}
	}

	// Static trie: auto-generate nodeID.phn entries from each origin's LSA.
	type nodeClaim struct {
		subnet *net.IPNet
	}
	bestNodes := make(map[string]nodeClaim)
	bestNodes[m.nodeID] = nodeClaim{ownSubnet}
	for _, lsa := range lsas {
		if lsa.Origin == "" || lsa.Origin == m.nodeID || lsa.Subnet == "" {
			continue
		}
		if _, conflict := subnetOverlapsOther(lsa.Origin, lsa.Subnet, authorized); conflict {
			continue
		}
		policy, hasPolicy := m.topology.PolicyFor(lsa.Origin)
		if hasPolicy && (policy == nil || !policy.AllowsSubnet(lsa.Subnet)) {
			continue
		}
		_, ipNet, err := net.ParseCIDR(lsa.Subnet)
		if err != nil {
			continue
		}
		bestNodes[lsa.Origin] = nodeClaim{ipNet}
	}
	// Insert nodeID.phn entries into unified domain trie as static
	for nid := range bestNodes {
		domainTrie.Insert(nid+"."+MeshDomainSuffix, nid, RouteSourceStatic)
	}
	// Diagnostic: log domain trie entries
	if len(bestNodes) > 0 {
		nodeIDs := make([]string, 0, len(bestNodes))
		for nid := range bestNodes {
			nodeIDs = append(nodeIDs, nid)
		}
		util.LogModuleInfo("mesh", "[DOMAIN-TRIE] node=%s entries=%v count=%d", m.nodeID, nodeIDs, len(bestNodes))
	}

	// Convert bestNodes to nodeMap for routeTable
	nodeMap := make(map[string]*nodeInfo)
	for nid, claim := range bestNodes {
		nodeMap[nid] = &nodeInfo{subnet: claim.subnet}
	}

	// Build the topology graph from the flooded link-state database and
	// compute best paths with Dijkstra. LSAs are version-gated and age out
	// after LSATTL, so no neighbor mutual-validation pass is needed.
	//
	// Next-hop hysteresis is deliberately absent (2026-12-09 qg/qgw incident):
	// retaining an incumbent next hop while the neighbouring node retains its
	// own incumbent produced a stable two-node forwarding loop (each kept the
	// other as next hop for the same destinations). Loop freedom of a link-
	// state protocol relies on every node forwarding on the SPF tree computed
	// from the same flooded graph; flap damping belongs at the origin, in the
	// 15% advertisement deadband of the flooded metric.
	graph := m.buildTopologyGraph(peers, lsas)
	bestPaths := dijkstra(graph, m.nodeID)

	// Diagnostic: log bestPaths for debugging
	if ForwardingTraceEnabled() {
		for nodeID, path := range bestPaths {
			linkNICID := tcpip.NICID(0)
			if path.LinkNIC != nil {
				linkNICID = path.LinkNIC.nicID
			}
			util.LogModuleDebug("mesh", "[MESH-DIJKSTRA] target=%s nextHop=%s cost=%.0f linkNIC=%d", nodeID, path.NextHop, path.Cost, linkNICID)
		}
	}

	// Build route trie for O(log R) lookup
	routeTrie := newRouteTrie()
	for i := range routes {
		routeTrie.Insert(routes[i].Prefix, &routes[i])
	}

	// Subnet → nodeID map for u-turn loop detection (Phase C): rebuilt with
	// each route snapshot so HandleMeshFrame lookups stay O(1). Covers every
	// address in a node's /16 (VIP/hostIP/GIP/EIP/fakeIP), so both relay
	// paths (bare mesh-CIDR packets and IPIP-encapsulated) are detected.
	// Key is the 4-byte masked network address (zero-alloc).
	subnetOwner := make(map[[4]byte]string, len(nodeMap)+1)
	for target, info := range nodeMap {
		if info.subnet != nil {
			if ip4 := info.subnet.IP.Mask(info.subnet.Mask).To4(); ip4 != nil {
				var key [4]byte
				copy(key[:], ip4)
				subnetOwner[key] = target
			}
		}
	}
	if m.subnet != nil {
		if ip4 := m.subnet.IP.Mask(m.subnet.Mask).To4(); ip4 != nil {
			var key [4]byte
			copy(key[:], ip4)
			subnetOwner[key] = m.nodeID
		}
	}

	// Direct senders for the transit fast path. One sender per node is enough
	// for the first version; multi-link quality selection stays in netstack.
	nextHopSenders := make(map[string]PeerSender, len(peers))
	for _, p := range peers {
		if p.Sender == nil {
			continue
		}
		if _, ok := nextHopSenders[p.NodeID()]; !ok {
			nextHopSenders[p.NodeID()] = p.Sender
		}
	}

	// Atomically swap in the new route table (lock-free for readers)
	m.routeTable.Store(&routeTable{
		gen:            m.routeGen.Add(1),
		routes:         routes,
		routeTrie:      routeTrie,
		domainTrie:     domainTrie,
		nodeMap:        nodeMap,
		bestPaths:      bestPaths,
		subnetOwner:    subnetOwner,
		nextHopSenders: nextHopSenders,
	})
	util.LogModuleInfo("mesh", "[MESH] routes installed: %d routes", len(routes))

	// Re-warm E2E sessions after topology changes so a peer restart does not
	// leave the next console/data packet to discover the stale session first.
	if m.E2EEnabled() {
		go m.keepalivePeersThrottled()
	}

	// Notify netstack of route change (for tunnel NIC updates)
	if m.onRouteChange != nil {
		m.onRouteChange()
	}

	for _, r := range routes {
		var nodeIDs []string
		for _, e := range r.Entries {
			nodeIDs = append(nodeIDs, e.NodeID)
		}
		util.LogModuleDebug("mesh", "[MESH]   %s -> %s", r.Prefix, strings.Join(nodeIDs, ", "))
	}
	// Log domain suffixes for debugging
	util.LogModuleInfo("mesh", "[MESH] domain trie: own suffixes=%v", domainSuffixes)
	for _, peer := range peers {
		if peer.Sender == nil {
			continue
		}
		if l := m.topology.GetLSA(peer.Sender.GetNodeID()); l != nil && len(l.Domains) > 0 {
			util.LogModuleInfo("mesh", "[MESH] domain trie: peer %s suffixes=%v", peer.Sender.GetNodeID(), l.Domains)
		}
	}
	// Log auto-generated nodeID.phn entries
	var autoDomains []string
	for nid := range bestNodes {
		if nid == m.nodeID {
			autoDomains = append(autoDomains, fmt.Sprintf("%s.phn(self)", nid))
		} else {
			autoDomains = append(autoDomains, fmt.Sprintf("%s.phn", nid))
		}
	}
	util.LogModuleInfo("mesh", "[MESH] domain trie: auto nodeID.phn entries=%v", autoDomains)
}

// findRoute returns the MeshRoute matching dstIP, or nil if no match.
// Uses route trie for O(log R) lookup instead of linear scan.
func (m *MeshManager) findRoute(dstIP net.IP) *MeshRoute {
	rt := m.getRouteTable()
	return rt.routeTrie.Lookup(dstIP)
}

// findNextHops returns the next hop peers for a given destination IP.
// Uses route trie for O(log R) lookup instead of linear scan.
func (m *MeshManager) findNextHops(dstIP net.IP) []PeerWithHop {
	rt := m.getRouteTable()

	// Step 1: Find route using trie (prefix → nodeIDs)
	route := rt.routeTrie.Lookup(dstIP)
	if route == nil {
		return nil
	}

	var targetNodeIDs []string
	for _, entry := range route.Entries {
		targetNodeIDs = append(targetNodeIDs, entry.NodeID)
	}
	if len(targetNodeIDs) == 0 {
		return nil
	}

	// Step 2: Use Dijkstra results to find best next hop
	peers := m.topology.GetAllPeers()

	// Find the best target based on Dijkstra path cost
	var bestNextHop string
	bestCost := 1e18
	for _, targetNodeID := range targetNodeIDs {
		if targetNodeID == m.nodeID {
			continue // skip self
		}
		if path, ok := rt.bestPaths[targetNodeID]; ok {
			if path.Cost < bestCost {
				bestCost = path.Cost
				bestNextHop = path.NextHop
			}
		}
	}

	if bestNextHop == "" {
		// Fallback: no Dijkstra path found, use old logic
		return m.findNextHopsFallback(targetNodeIDs, peers)
	}

	// Find ALL peers that connect to the best next hop node
	// (multiple links to same node = multiple peers with same NodeID)
	var result []PeerWithHop
	for _, peer := range peers {
		if peer.Sender != nil && peer.NodeID() == bestNextHop {
			result = append(result, PeerWithHop{Peer: peer.Sender, Hop: 1})
		}
	}

	return result
}

// findNextHopsFallback is the fallback logic when Dijkstra paths are not
// available. The LSDB is the only source: a direct peer is a candidate when it
// is the target itself, or when it is the neighbor we learned the target's LSA
// from (NodeLSA.via). Returns ALL links to each candidate for load balancing.
func (m *MeshManager) findNextHopsFallback(targetNodeIDs []string, peers []*PeerInfo) []PeerWithHop {
	seen := make(map[PeerSender]bool)
	var result []PeerWithHop
	add := func(sender PeerSender) {
		if sender == nil || seen[sender] {
			return
		}
		seen[sender] = true
		result = append(result, PeerWithHop{Peer: sender, Hop: 1})
	}
	for _, targetNodeID := range targetNodeIDs {
		if targetNodeID == m.nodeID {
			continue
		}
		via := ""
		if l := m.topology.GetLSA(targetNodeID); l != nil {
			via = l.via
		}
		for _, peer := range peers {
			if peer.Sender == nil {
				continue
			}
			nodeID := peer.NodeID()
			if nodeID == targetNodeID || (via != "" && nodeID == via) {
				add(peer.Sender)
			}
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Peer.GetNodeID() < result[j].Peer.GetNodeID()
	})
	return result
}

// criticalWorker processes critical events that must not be dropped.
// These events modify topology and must be processed serially.
func (m *MeshManager) criticalWorker() {
	for {
		select {
		case <-m.closeCh:
			return
		case ev := <-m.criticalCh:
			switch ev.kind {
			case peerRegister:
				m.topology.RegisterPeer(ev.sender)
				m.updateTopologySnapshot()
				m.recomputeRoutes()
				util.LogModuleInfo("mesh", "[MESH] peer registered: %s", ev.sender.GetNodeID())
				if m.OnPeerRegistered != nil {
					go m.OnPeerRegistered(ev.sender.GetNodeID())
				}
				// Trigger gossip broadcast (non-critical, can be dropped)
				select {
				case m.normalCh <- meshEvent{kind: gossipBroadcast}:
				default:
				}

			case peerUnregister:
				nodeID := ev.sender.GetNodeID()
				m.topology.UnregisterPeer(ev.sender)
				m.updateTopologySnapshot()
				m.recomputeRoutes()
				util.LogModuleInfo("mesh", "[MESH] peer unregistered: %s", nodeID)

			case processGossip:
				info := ev.gossip
				util.LogModuleDebug("mesh", "[MESH] gossip from %s: routes=%d domainSuffixes=%d claimedSubnets=%d",
					ev.sender.GetNodeID(), len(info.Routes), len(info.DomainSuffixes), len(info.ClaimedSubnets))
				// 重复身份检测（只读告警，不影响转发）：self-origin 的更高版本
				// LSA 只可能来自另一个持有同一私钥的实例。
				m.checkForeignSelfLSA(info.ClaimedSubnets)
				// 名单必须先于 LSA/证书处理：同一帧同时携带 roster+cert+LSA 时，
				// 证书准入和 required 校验都要使用本帧的新 roster。
				m.handleRosters(ev.sender, info.Rosters)
				m.handlePolicies(ev.sender, info.Policies)
				m.respondCertRequests(ev.sender, info.CertRequests)
				if accepted, _ := m.topology.UpdateGossip(ev.sender, info); accepted {
					m.updateTopologySnapshot()
					m.recomputeRoutes()
					db.BumpRuntimeVersion("mesh")
				}
				m.requestMissingCerts(ev.sender, info.CertDigests)
				// LSDB 摘要对账（设计 §7）：本端更新者推送、对端更新者拉取。
				m.handleDigestSync(ev.sender, info.Digests)
				// Subnet conflict: reselectSubnet persists the new subnet and exits
				// the process (exit 0) — the watchdog restarts us with the new identity.
				// If allocation/persist fails it returns false and we keep the old subnet.
				m.checkSubnetConflict()

			case recomputeRoute:
				m.recomputeRoutes()
			}
		}
	}
}

func peerSupportsCertSync(sender PeerSender) bool {
	p, ok := sender.(interface{ SupportsCertSync() bool })
	return ok && p.SupportsCertSync()
}

// peerSupportsGossipIncremental 仅当对端显式声明 gossip-incremental-v1 时
// 才发增量洪泛；老 build（capabilities 恒空）继续收全量，行为完全不变。
func peerSupportsGossipIncremental(sender PeerSender) bool {
	p, ok := sender.(interface{ SupportsGossipIncremental() bool })
	return ok && p.SupportsGossipIncremental()
}

func (m *MeshManager) respondCertRequests(sender PeerSender, requests []string) {
	if len(requests) == 0 || !peerSupportsCertSync(sender) {
		return
	}
	certs := m.topology.CertsFor(requests)
	if len(certs) == 0 {
		return
	}
	info := GossipInfo{
		Cmd:                "gossip",
		ProtocolVersion:    P2PProtocolVersion,
		MinProtocolVersion: P2PProtocolVersionMin,
		CertDigests:        m.topology.CertDigests(),
		Certs:              certs,
	}
	if data, err := json.Marshal(info); err == nil {
		sender.SendGossip(data)
	}
}

func (m *MeshManager) requestMissingCerts(sender PeerSender, digests []CertDigest) {
	if len(digests) == 0 || !peerSupportsCertSync(sender) {
		return
	}
	missing := m.topology.NoteCertDigests(digests, 30*time.Second)
	if len(missing) == 0 {
		return
	}
	info := GossipInfo{
		Cmd:                "gossip",
		ProtocolVersion:    P2PProtocolVersion,
		MinProtocolVersion: P2PProtocolVersionMin,
		CertRequests:       missing,
	}
	if data, err := json.Marshal(info); err == nil {
		sender.SendGossip(data)
	}
}

// topologyDigests 汇总自身拓扑 LSA 版本 + LSDB 全部条目的版本向量（含名单等）。
func (m *MeshManager) topologyDigests(ownVersion uint64) []LSADigest {
	out := m.topology.Digests()
	out = append(out, LSADigest{Type: LSATypeTopology, Origin: m.nodeID, Version: ownVersion})
	return out
}

// handleDigestSync 处理对端 gossip 携带的 LSDB 摘要（设计 §7）：
// 本端更新者单播推送；对端更新者发 FrameGossipPull 拉取。
// 拓扑负载走 ClaimedSubnets，名单负载走 Rosters 字段。
func (m *MeshManager) handleDigestSync(sender PeerSender, digests []LSADigest) {
	if sender == nil || len(digests) == 0 {
		return
	}
	push, want := m.topology.SyncDiff(digests, m.nodeID)
	info := GossipInfo{
		Cmd:                "gossip",
		ProtocolVersion:    P2PProtocolVersion,
		MinProtocolVersion: P2PProtocolVersionMin,
	}
	pushOrigins := make([]string, 0, len(push))
	for _, l := range push {
		if l.Origin == "" {
			continue
		}
		pushOrigins = append(pushOrigins, l.Origin)
		switch l.Type {
		case LSATypeRoster:
			if l.Roster != nil {
				info.Rosters = append(info.Rosters, *l.Roster)
			}
		case LSATypePolicy:
			if l.Policy != nil {
				info.Policies = append(info.Policies, *l.Policy)
			}
		default: // LSATypeTopology / 0
			info.ClaimedSubnets = append(info.ClaimedSubnets, GossipClaimedSubnet{
				Subnet:    l.Subnet,
				NodeID:    l.Origin,
				Version:   l.Version,
				Hop:       1,
				Neighbors: l.Neighbors,
				Routes:    l.Routes,
				Domains:   l.Domains,
				Caps:      l.Caps,
				SignedV3:  l.SignedV3,
				SigV3:     l.SigV3,
				SignedV4:  l.SignedV4,
				SigV4:     l.SigV4,
			})
		}
	}
	if peerSupportsCertSync(sender) {
		info.CertDigests = m.topology.CertDigests()
	} else if len(pushOrigins) > 0 {
		info.Certs = m.topology.CertBundle(pushOrigins)
	}
	if info.ClaimedSubnets != nil || info.Rosters != nil || info.Policies != nil {
		if data, err := json.Marshal(info); err == nil {
			sender.SendGossip(data)
		}
	}
	if len(want) > 0 {
		if data, err := json.Marshal(want); err == nil {
			sender.SendGossipPull(data)
		}
	}
}

// handleRosters 验证并吸收对端洪泛来的名单 LSA（设计 §8）：
//   - 本节点已部署身份：CA 签名必须有效，否则丢弃并告警（疑似伪造名单）；
//   - 未部署（optional 混跑）：无法验签，接受但告警（untrusted，S7 收敛）；
//   - epoch 单调由 LSDB floor 保证（旧名单不可复活）。
func (m *MeshManager) handleRosters(sender PeerSender, rosters []RosterLSA) {
	if sender == nil || len(rosters) == 0 {
		return
	}
	id := identity.Current()
	var caCerts []*x509.Certificate
	if id != nil {
		caCerts = id.MessageTrustCAs()
	}
	rosterChanged := false
	for i := range rosters {
		r := rosters[i]
		if id == nil {
			util.LogModuleWarn("mesh", "roster epoch %d accepted UNVERIFIED (identity/ 未部署, optional 混跑期)", r.Epoch)
		} else if err := identity.VerifyRoster(&r, caCerts...); err != nil {
			util.LogModuleWarn("mesh", "roster epoch %d from %s rejected: %v", r.Epoch, sender.GetNodeID(), err)
			continue
		}
		if len(r.Entries) == 0 {
			continue // 空名单多为异常签发，不吸收
		}
		m.topology.mu.Lock()
		accepted, _ := m.topology.upsertLSALocked(&NodeLSA{
			Type:    LSATypeRoster,
			Origin:  RosterOrigin,
			Version: r.Epoch,
			Roster:  &r,
		})
		m.topology.mu.Unlock()
		if accepted {
			rosterChanged = true
			util.LogModuleInfo("mesh", "[MESH] cert roster updated: epoch=%d entries=%d (via %s)",
				r.Epoch, len(r.Entries), sender.GetNodeID())
		}
	}
	if rosterChanged {
		if m.topology.ReconcileCertsWithRoster() {
			m.recomputeRoutes()
		}
		db.BumpRuntimeVersion("mesh")
	}
}

// handlePolicies 验证并吸收对端洪泛来的授权策略 LSA（设计 §8.1）：
//   - 已部署身份：CA 签名必须有效，否则丢弃并告警；
//   - 未部署（optional 混跑）：接受但告警（untrusted）；
//   - epoch 单调由 LSDB floor 保证（旧策略不可复活）。
func (m *MeshManager) handlePolicies(sender PeerSender, policies []PolicyLSA) {
	if sender == nil || len(policies) == 0 {
		return
	}
	id := identity.Current()
	var caCerts []*x509.Certificate
	if id != nil {
		caCerts = id.MessageTrustCAs()
	}
	changed := false
	for i := range policies {
		p := policies[i]
		if id == nil {
			util.LogModuleWarn("mesh", "policy epoch %d accepted UNVERIFIED (identity/ 未部署, optional 混跑期)", p.Epoch)
		} else if err := identity.VerifyPolicy(&p, caCerts...); err != nil {
			util.LogModuleWarn("mesh", "policy epoch %d from %s rejected: %v", p.Epoch, sender.GetNodeID(), err)
			continue
		}
		if err := identity.NormalizePolicy(&p); err != nil {
			util.LogModuleWarn("mesh", "policy epoch %d from %s rejected: %v", p.Epoch, sender.GetNodeID(), err)
			continue
		}
		if len(p.Entries) == 0 {
			continue
		}
		m.topology.mu.Lock()
		accepted, _ := m.topology.upsertLSALocked(&NodeLSA{
			Type:    LSATypePolicy,
			Origin:  PolicyOrigin,
			Version: p.Epoch,
			Policy:  &p,
		})
		m.topology.mu.Unlock()
		if accepted {
			changed = true
			util.LogModuleInfo("mesh", "[MESH] authorization policy updated: epoch=%d entries=%d (via %s)",
				p.Epoch, len(p.Entries), sender.GetNodeID())
		}
	}
	if changed {
		m.topology.ReconcileLSAsWithPolicy()
		m.recomputeRoutes()
		db.BumpRuntimeVersion("mesh")
	}
}

// PublishPolicy 注入一份 CA/授权方签发的策略（admin API 调用，部署机下发入口）。
// 必须本节点已部署身份（否则无法验签）；验签通过且 epoch 更新才入 LSDB，
// 并触发立即洪泛。
func (m *MeshManager) PublishPolicy(p *PolicyLSA) error {
	id := identity.Current()
	if id == nil {
		return fmt.Errorf("identity/ 未部署，无法验证策略签名（先部署节点身份）")
	}
	caCerts := id.MessageTrustCAs()
	if len(caCerts) == 0 {
		return fmt.Errorf("本地无 roster/policy 验签 CA")
	}
	if err := identity.VerifyPolicy(p, caCerts...); err != nil {
		return fmt.Errorf("策略签名无效: %w", err)
	}
	if err := identity.NormalizePolicy(p); err != nil {
		return fmt.Errorf("策略内容无效: %w", err)
	}
	if p.Epoch == 0 {
		return fmt.Errorf("策略 epoch 必须为正")
	}
	if cur := m.topology.GetPolicy(); cur != nil && p.Epoch <= cur.Version {
		return fmt.Errorf("策略 epoch %d 不大于当前 %d（拒绝旧策略/重放）", p.Epoch, cur.Version)
	}
	m.topology.mu.Lock()
	accepted, _ := m.topology.upsertLSALocked(&NodeLSA{
		Type:    LSATypePolicy,
		Origin:  PolicyOrigin,
		Version: p.Epoch,
		Policy:  p,
	})
	m.topology.mu.Unlock()
	if !accepted {
		return fmt.Errorf("策略未被 LSDB 接受（epoch %d 不高于现有版本）", p.Epoch)
	}
	util.LogModuleInfo("mesh", "[MESH] authorization policy published: epoch=%d entries=%d", p.Epoch, len(p.Entries))
	m.topology.ReconcileLSAsWithPolicy()
	m.recomputeRoutes()
	db.BumpRuntimeVersion("mesh")
	m.TriggerGossip()
	return nil
}

// CurrentPolicy 返回当前生效策略（只读副本）；无策略时返回 nil。
func (m *MeshManager) CurrentPolicy() *PolicyLSA {
	pl := m.topology.GetPolicy()
	if pl == nil || pl.Policy == nil {
		return nil
	}
	out := *pl.Policy
	return &out
}

// PublishRoster 注入一份 CA 签发的名单（admin API 调用，部署机下发入口）。
// 必须本节点已部署身份（否则无法验签）；验签通过且 epoch 更新才入 LSDB，
// 并触发立即洪泛。
func (m *MeshManager) PublishRoster(r *RosterLSA) error {
	id := identity.Current()
	if id == nil {
		return fmt.Errorf("identity/ 未部署，无法验证名单签名（先部署节点身份）")
	}
	caCerts := id.MessageTrustCAs()
	if len(caCerts) == 0 {
		return fmt.Errorf("本地无 roster/policy 验签 CA")
	}
	if err := identity.VerifyRoster(r, caCerts...); err != nil {
		return fmt.Errorf("名单签名无效: %w", err)
	}
	if r.Epoch == 0 {
		return fmt.Errorf("名单 epoch 必须为正")
	}
	if cur := m.topology.GetRoster(); cur != nil && r.Epoch <= cur.Version {
		return fmt.Errorf("名单 epoch %d 不大于当前 %d（拒绝旧名单/重放）", r.Epoch, cur.Version)
	}
	m.topology.mu.Lock()
	accepted, _ := m.topology.upsertLSALocked(&NodeLSA{
		Type:    LSATypeRoster,
		Origin:  RosterOrigin,
		Version: r.Epoch,
		Roster:  r,
	})
	m.topology.mu.Unlock()
	if !accepted {
		return fmt.Errorf("名单未被 LSDB 接受（epoch %d 不高于现有版本）", r.Epoch)
	}
	util.LogModuleInfo("mesh", "[MESH] cert roster published: epoch=%d entries=%d", r.Epoch, len(r.Entries))
	if m.topology.ReconcileCertsWithRoster() {
		m.recomputeRoutes()
	}
	db.BumpRuntimeVersion("mesh")
	m.TriggerGossip()
	return nil
}

// AuthorizePeerIdentity binds a verified P2P TLS certificate to the CA roster.
func (m *MeshManager) AuthorizePeerIdentity(nodeID, fingerprint string) bool {
	return m.topology.PeerAuthorized(nodeID, fingerprint)
}

// CurrentRoster 返回当前生效名单（只读副本）；无名单时返回 nil。
func (m *MeshManager) CurrentRoster() *RosterLSA {
	rl := m.topology.GetRoster()
	if rl == nil || rl.Roster == nil {
		return nil
	}
	out := *rl.Roster
	return &out
}

// HandleGossipPull 响应对端的 FrameGossipPull（LSR）：回送所请求 (type,origin)
// 的最新 LSA。由 p2p 层收到拉取帧时调用；MeshHandler 接口成员。
func (m *MeshManager) HandleGossipPull(sender PeerSender, wanted []LSADigest) {
	if sender == nil || len(wanted) == 0 {
		return
	}
	info := GossipInfo{
		Cmd:                "gossip",
		ProtocolVersion:    P2PProtocolVersion,
		MinProtocolVersion: P2PProtocolVersionMin,
	}
	pullOrigins := make([]string, 0, len(wanted))
	for _, w := range wanted {
		if w.Origin == m.nodeID {
			continue // 自己的 LSA 由周期宣告，不响应回声拉取
		}
		ty := w.Type
		if ty == 0 {
			ty = LSATypeTopology
		}
		pullOrigins = append(pullOrigins, w.Origin)
		switch ty {
		case LSATypeRoster:
			if w.Origin != RosterOrigin {
				continue
			}
			if rl := m.topology.GetRoster(); rl != nil && rl.Roster != nil {
				info.Rosters = append(info.Rosters, *rl.Roster)
			}
		case LSATypePolicy:
			if w.Origin != PolicyOrigin {
				continue
			}
			if pl := m.topology.GetPolicy(); pl != nil && pl.Policy != nil {
				info.Policies = append(info.Policies, *pl.Policy)
			}
		default: // LSATypeTopology
			if l := m.topology.GetLSA(w.Origin); l != nil {
				info.ClaimedSubnets = append(info.ClaimedSubnets, GossipClaimedSubnet{
					Subnet:    l.Subnet,
					NodeID:    l.Origin,
					Version:   l.Version,
					Hop:       1,
					Neighbors: l.Neighbors,
					Routes:    l.Routes,
					Domains:   l.Domains,
					Caps:      l.Caps,
					SignedV3:  l.SignedV3,
					SigV3:     l.SigV3,
					SignedV4:  l.SignedV4,
					SigV4:     l.SigV4,
				})
			}
		}
	}
	if peerSupportsCertSync(sender) {
		info.CertDigests = m.topology.CertDigests()
	} else if len(pullOrigins) > 0 {
		info.Certs = m.topology.CertBundle(pullOrigins)
	}
	if info.ClaimedSubnets == nil && info.Rosters == nil && info.Policies == nil {
		return
	}
	if data, err := json.Marshal(info); err == nil {
		sender.SendGossip(data)
	}
}

// gossipWorker processes non-critical events that can be dropped if the queue is full.
// These events read topology but don't modify it (except for broadcasting).
//
// gossip v2 G2 节奏拆分：信令帧 15s 独立节奏（FSM 宣告），LSDB 洪泛按
// gossipIntervalSeconds（缺省 60s，可配置）；Phase 1 起洪泛只发变化项
// （未声明 gossip-incremental-v1 的对端仍收全量）。prune 用联动 TTL。
func (m *MeshManager) gossipWorker() {
	signalTicker := time.NewTicker(15 * time.Second)
	defer signalTicker.Stop()
	interval := time.Duration(m.gossipIntervalSeconds) * time.Second
	if interval <= 0 {
		interval = 60 * time.Second
	}
	fullTicker := time.NewTicker(interval)
	defer fullTicker.Stop()

	for {
		select {
		case <-m.closeCh:
			return
		case <-signalTicker.C:
			// Expire LSAs whose origin stopped refreshing. This is what
			// converges a partitioned island to zero: no relay can keep an
			// advertisement alive past LSATTL once its origin is gone.
			// TTL 与兜底周期联动（gossip v2 G1：TTL = max(45s, 4×interval)）。
			ttl := m.lsaTTL()
			if m.topology.pruneStaleLSAs(ttl) {
				m.recomputeRoutes()
				db.BumpRuntimeVersion("mesh")
				util.LogModuleInfo("mesh", "[MESH] expired stale LSAs (ttl=%s)", ttl)
			}
			// per-link 信令帧（独立节奏，FSM 宣告；与 LSDB 解耦）。
			m.sendLinkSignals()
		case <-fullTicker.C:
			m.floodLSDBIncremental()
		case ev := <-m.normalCh:
			switch ev.kind {
			case gossipBroadcast:
				m.floodLSDBIncremental()
				m.sendLinkSignals()
			case configUpdate:
				m.recomputeRoutes()
				m.broadcastGossip()
				db.BumpRuntimeVersion("mesh")
				m.mu.RLock()
				util.LogModuleInfo("mesh", "[MESH] config updated: domainSuffixes=%v advertise=%v", m.domainSuffixes, m.advertise)
				m.mu.RUnlock()
			}
		}
	}
}

// updateTopologySnapshot creates an atomic snapshot of topology.peers for lock-free reads.
// Called by criticalWorker after modifying topology.peers.
func (m *MeshManager) updateTopologySnapshot() {
	m.topology.mu.RLock()
	peersCopy := make([]*PeerInfo, len(m.topology.peers))
	copy(peersCopy, m.topology.peers)
	m.topology.mu.RUnlock()

	snapshot := &TopologySnapshot{peers: peersCopy}
	m.topologySnapshot.Store(snapshot)
}

// getTopologySnapshot returns the current topology snapshot (lock-free).
func (m *MeshManager) getTopologySnapshot() []*PeerInfo {
	if snapshot := m.topologySnapshot.Load(); snapshot != nil {
		return snapshot.(*TopologySnapshot).peers
	}
	return nil
}

type meshEventKind int

const (
	// Critical events (criticalCh) - blocking, never dropped
	peerRegister meshEventKind = iota
	peerUnregister
	peerUnregisterByNodeID
	processGossip
	recomputeRoute

	// Normal events (normalCh) - non-blocking, can be dropped
	gossipBroadcast
	configUpdate
)

type meshEvent struct {
	kind   meshEventKind
	sender PeerSender
	gossip GossipInfo // for processGossip
}

func (m *MeshManager) broadcastGossip() {
	m.floodLSDBIncremental()
	m.sendLinkSignals()
}

// floodLSDBIncremental 增量 LSDB 洪泛（gossip Phase 1）：自身 LSA + 自上次
// 洪泛以来变化的 LSA + Digests。对端缺口由 Digests/FrameGossipPull 补齐；
// 自身 LSA 每帧都带，兼作周期 refresh（内容未变时版本不变）。
// 未声明 gossip-incremental-v1 的对端继续收全量（兼容路径）；bootstrap 全量
// 由 BuildGossipInfo 承担。
func (m *MeshManager) floodLSDBIncremental() {
	if m.p2p == nil {
		util.LogModuleDebug("mesh", "[MESH] floodLSDB: p2p is nil")
		return
	}
	// Use snapshot for lock-free reads (design: gossipWorker reads from snapshot)
	allPeers := m.getTopologySnapshot()
	if len(allPeers) == 0 {
		util.LogModuleDebug("mesh", "[MESH] floodLSDB: no peers")
		return
	}

	m.mu.RLock()
	advertise := make([]string, len(m.advertise))
	copy(advertise, m.advertise)
	domainSuffixes := make([]string, len(m.domainSuffixes))
	copy(domainSuffixes, m.domainSuffixes)
	m.mu.RUnlock()

	// Our own LSA: one authoritative advertisement, versioned by us on every
	// issuance. Peers refill their LastSeen only from these newer versions,
	// so a relayed copy can never keep a partitioned origin alive.
	ownLSA := m.buildOwnLSA(allPeers, advertise, domainSuffixes)
	// 内容驱动版本（gossip v2 G1）：内容未变复用版本号（同版本重发刷新对端
	// LastSeen），不写库；内容变化才 bump。
	m.resolveOwnLSAVersion(&ownLSA)
	// LSA 原始作者签名（设计 §7）：identity/ 在场才签；v3 恒签，带
	// capacity 时另签 v4。
	if id := identity.Current(); id != nil {
		if err := SignTopologyLSA(id.Certificate.PrivateKey, &ownLSA); err != nil {
			util.LogModuleWarn("mesh", "sign own LSA: %v", err)
		}
	}

	// 只取水位之后变化的条目（自身 LSA 不入 LSDB，始终随帧发送）。水位在
	// 发送前推进：本端洪泛由 gossipWorker 串行执行；连接中断后对端会以
	// bootstrap 全量重新同步，因此推进水位不会造成永久缺口。
	changed, cur := m.topology.ChangedSince(m.incRev.Load())
	m.incRev.Store(cur)
	var full []*NodeLSA
	fullLSAs := func() []*NodeLSA {
		if full == nil {
			full = m.topology.GetLSAs()
		}
		return full
	}

	certDigests := m.topology.CertDigests()
	debug := util.GetModuleLogLevel("mesh") <= util.LogLevelDebug
	for _, peer := range allPeers {
		if peer.Sender == nil {
			continue
		}
		peerID := peer.NodeID()

		// 对端显式声明 gossip-incremental-v1 才发增量；老 build 继续收全量。
		incremental := peerSupportsGossipIncremental(peer.Sender)
		var lsas []*NodeLSA
		if incremental {
			lsas = changed
		} else {
			lsas = fullLSAs()
		}

		claims := make([]GossipClaimedSubnet, 0, len(lsas)+1)
		claims = append(claims, ownLSA)
		bundleOrigins := make([]string, 0, len(lsas)+1)
		bundleOrigins = append(bundleOrigins, m.nodeID)
		for _, l := range lsas {
			bundleOrigins = append(bundleOrigins, l.Origin)
			// Split horizon: never send an origin its own LSA back, and never
			// echo our own (we are the authority for it).
			if l.Origin == "" || l.Origin == m.nodeID || l.Origin == peerID {
				continue
			}
			claims = append(claims, GossipClaimedSubnet{
				Subnet:    l.Subnet,
				NodeID:    l.Origin,
				Version:   l.Version,
				Hop:       1,
				Neighbors: l.Neighbors,
				Routes:    l.Routes,
				Domains:   l.Domains,
				Caps:      l.Caps,
				SignedV3:  l.SignedV3,
				SigV3:     l.SigV3,
				SignedV4:  l.SignedV4,
				SigV4:     l.SigV4,
			})
		}

		info := GossipInfo{
			Cmd:             "gossip",
			ProtocolVersion: P2PProtocolVersion,
			Seq:             peer.Sender.GetLocalSeq(), // 对端用它设置 RemoteSeq（§5.3）
			ClaimedSubnets:  claims,
		}
		if peerSupportsCertSync(peer.Sender) {
			// New-new：只发摘要，按需拉取 DER；不再每帧携带证书束。
			info.CertDigests = certDigests
		} else {
			// 旧节点不认识摘要：保留一次性兼容的全量束，直至全网升级。
			// 多跳证书分发（G3 修订）：束覆盖本帧全部 LSA origin，接收方据此
			// 验证中继而来的签名 LSA。
			certBundle := m.topology.CertBundle(bundleOrigins)
			if id := identity.Current(); id != nil && len(id.Certificate.Certificate) > 0 {
				certBundle = append([][]byte{id.Certificate.Certificate[0]}, certBundle...)
				info.Cert = id.Certificate.Certificate[0]
			}
			info.Certs = certBundle
		}
		// LSDB 摘要（版本向量）：对端据此双向对账（设计 §7）——本端更新者由
		// 对端拉取，对端更新者由本端拉取；重启/分区恢复不再依赖下一次周期洪泛。
		info.Digests = m.topologyDigests(ownLSA.Version)
		// 名单 LSA（CA 签名白名单）随每次 gossip 洪泛：体量小、变更低频。
		if rl := m.topology.GetRoster(); rl != nil && rl.Roster != nil {
			info.Rosters = []RosterLSA{*rl.Roster}
		}
		// 授权策略与名单同属慢变信任面，随同一帧洪泛。
		if pl := m.topology.GetPolicy(); pl != nil && pl.Policy != nil {
			info.Policies = []PolicyLSA{*pl.Policy}
		}
		// UDP 腿协商字段必须经每条 gossip 路径注入（设计 §3 R1）：缺省即"停止宣告"，
		// 会把对端 FSM 协商状态周期性强拆。
		info.UDP, info.UDPPort = peer.Sender.GossipFields()
		// LaneAck 门控字段同契约注入（§3.2）：声明恒在，rx/gauge 内容取决于
		// 对端声明的 wantTx/wantGauge —— 需求即协商，无握手帧。
		info.Lack, info.WantTx, info.WantGauge, info.LaneRx, info.Gauge = peer.Sender.LaneAckFields()
		// MESH 数据腿能力位同契约注入（htunnel §3.3）：缺省即"不宣告"，
		// 会把对端腿 FSM 每个 gossip 周期打回 backoff，永远无法激活。
		info.Mesh = peer.Sender.MeshCapable()
		data, err := json.Marshal(info)
		if err != nil {
			continue
		}
		if debug {
			util.LogModuleDebug("mesh", "[GOSSIP-OUT] to=%s incremental=%v claims=%s bytes=%d",
				peerID, incremental, summarizeGossipClaims(claims), len(data))
		} else {
			util.LogModuleDebug("mesh", "[MESH] sending gossip to %s: claimedSubnets=%d", peerID, len(claims))
		}
		peer.Sender.SendGossip(data)
	}
}

// sendLinkSignals per-link 信令帧广播（gossip v2 G0/G2）：对每个邻居直发
// FrameLinkSignal（信令子集 + LegMTU 直声明），与 LSDB 洪泛节奏解耦。
func (m *MeshManager) sendLinkSignals() {
	if m.p2p == nil {
		return
	}
	for _, peer := range m.getTopologySnapshot() {
		if peer.Sender == nil {
			continue
		}
		udp, udpPort := peer.Sender.GossipFields()
		lack, wantTx, wantGauge, laneRx, gauge := peer.Sender.LaneAckFields()
		signal := GossipInfo{
			UDP:       udp,
			UDPPort:   udpPort,
			Mesh:      peer.Sender.MeshCapable(),
			LegMTU:    peer.Sender.GetLegMTU(),
			Lack:      lack,
			WantTx:    wantTx,
			WantGauge: wantGauge,
			LaneRx:    laneRx,
			Gauge:     gauge,
		}
		if data, err := json.Marshal(signal); err == nil {
			util.LogModuleDebug("mesh", "[SIGNAL-OUT] to=%s bytes=%d udp=%v mesh=%v legMtu=%d",
				peer.NodeID(), len(data), signal.UDP, signal.Mesh, signal.LegMTU)
			peer.Sender.SendLinkSignal(data)
		}
	}
}

// buildOwnLSA assembles this node's single authoritative link-state
// advertisement: its subnet, its direct links, and the prefixes/domains it
// owns. The caller assigns Version.
func (m *MeshManager) buildOwnLSA(allPeers []*PeerInfo, advertise, domainSuffixes []string) GossipClaimedSubnet {
	neighborMap := make(map[string]*GossipNeighbor)
	for _, peer := range allPeers {
		if peer.Sender == nil {
			continue
		}
		nodeID := peer.NodeID()
		if nodeID == "" || nodeID == m.nodeID {
			continue
		}
		if _, ok := neighborMap[nodeID]; !ok {
			neighborMap[nodeID] = &GossipNeighbor{NodeID: nodeID, Links: []GossipLink{}}
		}
		localSeq := peer.Sender.GetLocalSeq()
		// Flood the effective leg budget, not just the operator declaration:
		// LinkNIC.LegMTU() = min(declared, DPLPMTUD-confirmed). A far leg whose
		// probe-confirmed MTU is lower than the global 1400 must narrow the
		// ingress pathMTU too, otherwise the source MSS over-sends and the leg
		// gate fragments/drops the outer packet.
		legMTU := peer.Sender.GetLegMTU()
		if nic := peer.Sender.GetLinkNIC(); nic != nil {
			legMTU = nic.LegMTU()
		}
		link := GossipLink{
			LocalSeq:     localSeq,
			RemoteSeq:    peer.Sender.GetRemoteSeq(),
			FriendlyName: peer.Sender.GetFriendlyName(), // empty for passive peers
			LegMTU:       legMTU,
		}
		// Cost 是 origin 本地量化后的 Dijkstra 链路成本（OSPF metric 语义，
		// 15% 迟滞防抖），也是新格式节点的唯一选路质量输入。原始 SRTT/loss
		// 由 resolveOwnLSAVersion 作为展示快照附加，不参与 routable 内容比较。
		if m.qualityTracker != nil {
			q := m.qualityTracker.Get(nodeID, localSeq)
			if cost, hasData := linkCostForPeer(m, peer.Sender); hasData {
				link.Cost = q.AdvertisedCost(cost, true)
			}
			// Capacity is directional: this value describes our outgoing
			// direction to the neighbor and is signed in the LSA (v4).
			if m.p2p != nil {
				if bps, ok := m.p2p.GetLinkCapacityByNodeSeq(nodeID, localSeq); ok {
					if adv, _ := q.AdvertisedCapacity(bps, true); adv > 0 {
						link.CapacityBps = adv
					}
				}
			}
		}
		neighborMap[nodeID].Links = append(neighborMap[nodeID].Links, link)
	}
	neighbors := make([]GossipNeighbor, 0, len(neighborMap))
	for _, n := range neighborMap {
		neighbors = append(neighbors, *n)
	}

	routes := make([]string, 0, len(advertise))
	for _, r := range advertise {
		if _, canon, ok := canonicalCIDR(r); ok {
			routes = append(routes, canon)
		}
	}
	return GossipClaimedSubnet{
		Subnet:    m.subnetStr,
		NodeID:    m.nodeID,
		Hop:       0,
		Neighbors: neighbors,
		Routes:    routes,
		Domains:   append([]string(nil), domainSuffixes...),
		Caps:      nodeCapabilities(),
	}
}

// nodeCapabilities lists this node's advertised capabilities (unsigned hints
// carried in the topology LSA for transport-format selection).
func nodeCapabilities() []string {
	return []string{CapabilityE2EPlaintextBootstrap}
}

// bumpOwnLSAVersion returns a strictly increasing version seeded from the wall
// clock and backed by a persisted value, so it never moves backwards across a
// restart or a clock step. The persisted value is the floor other nodes keep
// after pruning a vanished incarnation.
func (m *MeshManager) bumpOwnLSAVersion() uint64 {
	m.ownLSAMu.Lock()
	defer m.ownLSAMu.Unlock()
	return m.bumpOwnLSAVersionLocked()
}

// ensureOwnLSAVersionLoadedLocked lazily loads the persisted own-LSA version
// floor. It never bumps: callers that need a new version call
// bumpOwnLSAVersionLocked afterwards.
func (m *MeshManager) ensureOwnLSAVersionLoadedLocked() {
	if m.ownLSALoaded {
		return
	}
	if db.IsInitialized() {
		if raw, err := db.GetRawKeyValue(ownLSAVersionBucket, m.nodeID); err == nil {
			if v, err := strconv.ParseUint(string(raw), 10, 64); err == nil {
				m.ownLSAVer = v
			}
		}
	}
	m.ownLSALoaded = true
}

func (m *MeshManager) bumpOwnLSAVersionLocked() uint64 {
	m.ensureOwnLSAVersionLoadedLocked()
	now := uint64(time.Now().UnixMilli())
	if now <= m.ownLSAVer {
		m.ownLSAVer++
	} else {
		m.ownLSAVer = now
	}
	if db.IsInitialized() {
		_ = db.PutRawKeyValue(ownLSAVersionBucket, m.nodeID, []byte(strconv.FormatUint(m.ownLSAVer, 10)))
	}
	return m.ownLSAVer
}

// currentOwnLSAVersion returns the highest own-LSA version issued by this
// process. It lazily loads the persisted floor so duplicate-identity detection
// works during the startup window before the first own LSA issuance.
func (m *MeshManager) currentOwnLSAVersion() uint64 {
	m.ownLSAMu.Lock()
	defer m.ownLSAMu.Unlock()
	m.ensureOwnLSAVersionLoadedLocked()
	return m.ownLSAVer
}

// checkForeignSelfLSA detects a second instance running with this node's
// identity. A relayed LSA with origin == self is normally an echo of our own
// issuance (same or older version) and is ignored by the LSDB. It is
// unambiguous evidence of a duplicate identity only when both hold:
//   - its version is higher than any version this process has issued, and
//   - its v3 signature verifies with THIS node's certificate.
//
// Only a holder of the node private key can produce such an LSA, and this
// process never issued a higher version — so the signal has no false positives
// from stale echoes. Alert-only by design: the claim is already ignored by
// UpdateGossip and nothing here touches forwarding.
func (m *MeshManager) checkForeignSelfLSA(claims []GossipClaimedSubnet) {
	if len(claims) == 0 {
		return
	}
	id := identity.Current()
	ownVer := m.currentOwnLSAVersion()
	if id == nil || id.Leaf == nil || ownVer == 0 {
		return
	}
	for i := range claims {
		cs := &claims[i]
		if cs.NodeID != m.nodeID || cs.Version <= ownVer {
			continue
		}
		body, err := VerifyTopologyLSA(cs, id.Leaf)
		if err != nil || body.Origin != m.nodeID || body.Version <= ownVer {
			continue
		}
		m.dupIdentityDetections.Add(1)
		now := time.Now().UnixNano()
		last := m.dupIdentityLastNano.Load()
		if now-last > int64(5*time.Minute) && m.dupIdentityLastNano.CompareAndSwap(last, now) {
			util.LogModuleError("mesh", "[MESH] duplicate node identity: relayed LSA for self=%s version=%d is newer than local %d and is signed by this node's key — another instance is running with the same identity; traffic may split between instances",
				m.nodeID, body.Version, ownVer)
		}
		return
	}
}

func quantizeDisplayQuality(srtt time.Duration, loss float64) (float64, float64) {
	ms := math.Round(float64(srtt) / float64(time.Millisecond))
	if ms < 1 {
		ms = 1
	}
	loss = math.Max(0, math.Min(1, loss))
	return ms, math.Round(loss*1000) / 1000
}

// populateOwnLSADisplayQualityLocked attaches a display-only quality snapshot
// to an LSA that is already being issued. Raw quality never drives a version;
// the previous issued LSA is the deadband baseline and same-version sends reuse
// that LSA verbatim in resolveOwnLSAVersion.
func (m *MeshManager) populateOwnLSADisplayQualityLocked(own *GossipClaimedSubnet) {
	if m.qualityTracker == nil {
		return
	}
	type linkKey struct {
		node          string
		local, remote uint16
	}
	previous := make(map[linkKey]GossipLink)
	if m.lastOwnLSA != nil {
		for _, n := range m.lastOwnLSA.Neighbors {
			for _, l := range n.Links {
				previous[linkKey{n.NodeID, l.LocalSeq, l.RemoteSeq}] = l
			}
		}
	}
	for ni := range own.Neighbors {
		for li := range own.Neighbors[ni].Links {
			link := &own.Neighbors[ni].Links[li]
			srtt, loss, valid := m.qualityTracker.Get(own.Neighbors[ni].NodeID, link.LocalSeq).DisplayStats()
			if !valid {
				link.SRTT, link.LossRate = 0, 0
				continue
			}
			srttMs, loss := quantizeDisplayQuality(srtt, loss)
			if old, ok := previous[linkKey{own.Neighbors[ni].NodeID, link.LocalSeq, link.RemoteSeq}]; ok && old.SRTT > 0 {
				if math.Abs(srttMs-old.SRTT) < math.Max(5, old.SRTT*0.10) {
					srttMs = old.SRTT
				}
				if math.Abs(loss-old.LossRate) < 0.01 {
					loss = old.LossRate
				}
			}
			link.SRTT, link.LossRate = srttMs, loss
		}
	}
}

// resolveOwnLSAVersion 内容驱动 + 周期刷新版本（gossip v2 G1，OSPF refresh
// 语义）：内容变化 → 立即 bump；内容未变 → 每 refreshInterval 周期性重
// originate（刷新全网 LastSeen）。中继重发的同版本副本不刷新 LastSeen。
func (m *MeshManager) resolveOwnLSAVersion(own *GossipClaimedSubnet) uint64 {
	m.ownLSAMu.Lock()
	defer m.ownLSAMu.Unlock()
	refreshDue := m.lastOwnLSA == nil ||
		time.Since(m.lastBumpAt) >= m.refreshInterval()
	if m.lastOwnLSA != nil && claimContentEqual(m.lastOwnLSA, own) && !refreshDue {
		*own = *m.lastOwnLSA
		return own.Version
	}
	m.populateOwnLSADisplayQualityLocked(own)
	own.Version = m.bumpOwnLSAVersionLocked()
	cp := *own
	m.lastOwnLSA = &cp
	m.lastBumpAt = time.Now()
	return own.Version
}

// refreshInterval 自身 LSA 周期性重 originate 间隔（秒）：TTL 的 1/3，
// 保证全网 LastSeen 在 versionTTL 内必然被刷新。
func (m *MeshManager) refreshInterval() time.Duration {
	return m.lsaTTL() / 3
}

// SetGossipInterval 设置 LSDB 兜底全量周期（秒，G2 使用）。
func (m *MeshManager) SetGossipInterval(seconds int) {
	if seconds < 15 {
		seconds = 15
	}
	m.gossipIntervalSeconds = seconds
}

// lsaTTL 计算拓扑 LSA 老化窗口（versionTTL）：必须 ≥ 4×refreshInterval——
// 3 跳传播链下每跳错相 1×周期，LastSeen 最坏已达 3×周期，TTL=3× 零余量
// 导致远端边振荡（2026-12-07 deskll/deskzq 实锤），改为 4× 留 1× 余量。
func (m *MeshManager) lsaTTL() time.Duration {
	interval := m.gossipIntervalSeconds
	if interval <= 0 {
		interval = 60
	}
	ttl := 4 * time.Duration(interval) * time.Second
	if ttl < LSATTL {
		ttl = LSATTL
	}
	return ttl
}

// qualityLoop periodically pulls ACK-based link quality stats from P2P layer
// and checks for peer connectivity issues.
func (m *MeshManager) qualityLoop() {
	util.LogModuleInfo("mesh", "[MESH] quality loop started (interval=10s)")
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-m.closeCh:
			return
		case <-ticker.C:
			m.updateACKStats()
			m.checkPeerConnectivity()
			// Local link quality changes don't alter the gossip payload, so
			// UpdateGossip's change detection never fires for them; recompute
			// routes on a fixed cadence instead (环路-2, unconditional like §4.3).
			select {
			case m.criticalCh <- meshEvent{kind: recomputeRoute}:
			default:
			}
		}
	}
}

// checkPeerConnectivity disconnects established links whose ACK updates have stalled.
func (m *MeshManager) checkPeerConnectivity() {
	if m.p2p == nil {
		return
	}

	allPeers := m.topology.GetAllPeers()
	for _, peer := range allPeers {
		if peer.Sender == nil {
			continue // not a direct peer
		}

		nodeID := peer.NodeID()
		localSeq := peer.Sender.GetLocalSeq()
		quality := m.qualityTracker.Get(nodeID, localSeq)

		// Disconnect only after ACK updates stall.
		if time.Since(quality.LastACKUpdate()) > 60*time.Second {
			// A sampled link that stops advancing is stale.
			_, _, _, _, sampleCount := m.p2p.GetLinkQualityStatsByNodeSeq(nodeID, localSeq)
			if sampleCount > 0 {
				// The control plane stopped progressing for this link.
				util.LogModuleWarn("mesh", "[MESH] peer %s (seq=%d) ACK updates stalled for 60s, disconnecting", nodeID, localSeq)
				m.p2p.StopPeerByNodeSeq(nodeID, localSeq)
				quality.Reset()
			}
		}
	}
}

// updateACKStats pulls ACK-based link quality stats from P2P layer (v7).
// This provides passive RTT and loss measurement without extra probe traffic.
func (m *MeshManager) updateACKStats() {
	if m.p2p == nil {
		return
	}

	allPeers := m.topology.GetAllPeers()
	util.LogModuleDebug("mesh", "[MESH-ACK] updateACKStats: %d peers", len(allPeers))
	for _, peer := range allPeers {
		if peer.Sender == nil {
			continue // not a direct peer
		}

		nodeID := peer.NodeID()
		localSeq := peer.Sender.GetLocalSeq()
		// Per-link lookup by (nodeID, localSeq) covers both active (proxied)
		// and passive (inbound) peers — ProxyName is empty for passive peers
		// and a lookup by empty proxy name would always miss.
		srtt, _, jitter, lossRate, sampleCount, lastSample := m.p2p.GetLinkQualityStatsWithSampleByNodeSeq(nodeID, localSeq)
		util.LogModuleDebug("mesh", "[MESH-ACK] peer=%s proxy=%s srtt=%v jitter=%v lossRate=%.4f samples=%d", nodeID, peer.Sender.GetProxyName(), srtt, jitter, lossRate, sampleCount)
		if srtt > 0 || lossRate > 0 {
			quality := m.qualityTracker.Get(nodeID, localSeq)
			quality.UpdateACKStatsWithSample(srtt, lastSample, lossRate, jitter, sampleCount)
		}
		// Directional delivered throughput, measured from ACKed bytes in p2p.
		// This is an owner-selection input, never part of the SPF cost.
		// Written unconditionally: 0 means the estimator expired (idle past
		// its TTL) and must clear the stale estimate.
		bps, _ := m.p2p.GetLinkCapacityByNodeSeq(nodeID, localSeq)
		m.qualityTracker.Get(nodeID, localSeq).UpdateCapacityStats(bps)
		// Carrier TCP retransmission rate (Linux TCP_INFO), sampled by delta.
		// This is the real link signal; the ping loss above is usually 0
		// because TCP retransmission hides it.
		if segs, retrans, ok := m.p2p.GetCarrierStatsByNodeSeq(nodeID, localSeq); ok {
			m.qualityTracker.Get(nodeID, localSeq).UpdateCarrierStats(segs, retrans)
		}
		// Egress health (Phase B): pulled every round so the drop window on
		// the p2p side stays aligned with this pull interval.
		if dropRate, sojournMs, ok := m.p2p.GetEgressStatsByNodeSeq(nodeID, localSeq); ok {
			quality := m.qualityTracker.Get(nodeID, localSeq)
			quality.UpdateEgressStats(dropRate, sojournMs)
		}
	}
}

// GetLinkQuality returns the quality metrics for a specific link.
func (m *MeshManager) GetLinkQuality(nodeID string, localSeq uint16) (avgRTT time.Duration, loss, jitter float64) {
	quality := m.qualityTracker.Get(nodeID, localSeq)
	return quality.Stats()
}

// GetLinkConsecutiveLost returns the consecutive ping-loss count for an exact
// link (StallMonitor L1 snapshot evidence).
func (m *MeshManager) GetLinkConsecutiveLost(nodeID string, localSeq uint16) int {
	if m.p2p == nil {
		return 0
	}
	return m.p2p.GetLinkConsecutiveLostByNodeSeq(nodeID, localSeq)
}

// CreateLinkNIC creates a new LinkNIC for a peer link (design §5.6).
// Called by P2P layer when a link is established (after hello completed).
// The sender is the PeerSender that this LinkNIC will use to send packets.
// Returns the created LinkNIC pointer that the peer will hold directly.
func (m *MeshManager) CreateLinkNIC(sender PeerSender, nodeID, subnet string) *LinkNIC {
	if m.netstack == nil {
		util.LogModuleError("mesh", "[MESH] cannot create LinkNIC: netstack not initialized")
		return nil
	}

	_, peerSubnet, err := net.ParseCIDR(subnet)
	if err != nil {
		util.LogModuleError("mesh", "[MESH] failed to parse peer %s subnet %s: %v", nodeID, subnet, err)
		return nil
	}

	linkNIC, err := m.netstack.CreateLinkNIC(sender, nodeID, peerSubnet)
	if err != nil {
		util.LogModuleError("mesh", "[MESH] failed to create LinkNIC for peer %s: %v", nodeID, err)
		return nil
	}

	util.LogModuleInfo("mesh", "[MESH] created LinkNIC for peer %s (subnet %s)", nodeID, subnet)
	return linkNIC
}

// DeleteLinkNIC removes a LinkNIC from the netstack (design §5.6).
// Called by P2P layer when a link is disconnected.
func (m *MeshManager) DeleteLinkNIC(linkNIC *LinkNIC) {
	if linkNIC == nil || m.netstack == nil {
		return
	}

	if err := m.netstack.DeleteLinkNIC(linkNIC); err != nil {
		util.LogModuleError("mesh", "[MESH] failed to delete LinkNIC %d: %v", linkNIC.nicID, err)
	} else {
		util.LogModuleInfo("mesh", "[MESH] deleted LinkNIC %d (peer %s)", linkNIC.nicID, linkNIC.peerNodeID)
	}
}

// GetLinkNICStats returns injection statistics for all LinkNICs.
func (m *MeshManager) GetLinkNICStats() map[string]struct {
	Packets uint64
	Bytes   uint64
	Drops   uint64
} {
	result := make(map[string]struct {
		Packets uint64
		Bytes   uint64
		Drops   uint64
	})
	if m.topology == nil {
		return result
	}

	// Iterate over all peers and collect stats from their LinkNICs.
	// Multiple links to the same nodeID collapse to the last one seen —
	// per-link granularity is available via the peer's own LinkNIC.
	allPeers := m.topology.GetAllPeers()
	for _, p := range allPeers {
		if p.Sender == nil {
			continue
		}
		linkNIC := p.Sender.GetLinkNIC()
		if linkNIC == nil {
			continue
		}
		packets, bytes, drops := linkNIC.InjectStats()
		nodeID := p.NodeID()
		result[nodeID] = struct {
			Packets uint64
			Bytes   uint64
			Drops   uint64
		}{packets, bytes, drops}
	}

	return result
}

func (m *MeshManager) GetChannelDropStats() (peerStats map[string]struct {
	DataDrops      uint64
	ControlChDrops uint64
	ReadDrops      uint64
	LaneDrops      uint64
	PrimaryDrops   uint64
	BudgetDrops    uint64
	DataQueueDrops uint64
}, meshInboundDrops uint64) {
	if m.p2p == nil {
		return nil, 0
	}
	return m.p2p.GetChannelDropStats()
}

// GetNetstackTCPStats returns gVisor TCP transport-layer counters.
func (m *MeshManager) GetNetstackTCPStats() map[string]uint64 {
	if m.netstack == nil {
		return nil
	}
	return m.netstack.TCPStats()
}

// GetNetstackTCPFlowDSACKSum returns the aggregate per-flow DSACK count.
func (m *MeshManager) GetNetstackTCPFlowDSACKSum() uint64 {
	if m.netstack == nil {
		return 0
	}
	return m.netstack.TCPFlowDSACKSum()
}

// GetNetstackTCPFlowDebug snapshots internal state of all live gVisor TCP
// endpoints (per-flow snd/rcv/cwnd/recovery/timer internals).
func (m *MeshManager) GetNetstackTCPFlowDebug() interface{} {
	if m.netstack == nil {
		return nil
	}
	return m.netstack.TCPFlowDebug(nil)
}

// GetNetstackDropStats returns TUN write failures and NIC1 (TUN-side channel
// endpoint) outbound-queue tail drops — packet-loss signals on the netstack
// side that have no P2P-queue counterpart.
func (m *MeshManager) GetNetstackDropStats() (tunWriteDrops, nicTxDrops uint64) {
	if m.netstack == nil {
		return 0, 0
	}
	return m.netstack.DropStats()
}

// selectBestPeer selects the best peer from candidates.
// Priority: lowest hop count first, then best link quality (lowest effectiveRTT) as tiebreaker.
// Falls back to random selection among min-hop candidates if no quality data.
func (m *MeshManager) selectBestPeer(candidates []PeerWithHop, dstIP net.IP) PeerSender {
	peers := m.selectBestPeers(candidates, dstIP)
	if len(peers) == 0 {
		return nil
	}
	return peers[0]
}

// selectBestPeers returns candidates sorted by preference (best first).
// Priority: lowest hop count first, then best link quality (lowest effectiveRTT) as tiebreaker.
func (m *MeshManager) selectBestPeers(candidates []PeerWithHop, dstIP net.IP) []PeerSender {
	if len(candidates) == 0 {
		return nil
	}

	// Find minimum hop count
	minHop := candidates[0].Hop
	for _, c := range candidates {
		if c.Hop < minHop {
			minHop = c.Hop
		}
	}

	// Filter candidates with min hop count
	var minHopCandidates []PeerWithHop
	for _, c := range candidates {
		if c.Hop == minHop {
			minHopCandidates = append(minHopCandidates, c)
		}
	}

	// Among min-hop candidates, sort by link cost (same linkCost metric as
	// Dijkstra, so first-hop link choice matches the path cost calculation).
	type peerQuality struct {
		peer    PeerSender
		cost    float64
		hasData bool
	}

	qualities := make([]peerQuality, len(minHopCandidates))
	anyData := false
	for i, c := range minHopCandidates {
		cost, hasData := linkCostForPeer(m, c.Peer)
		if hasData {
			anyData = true
		}
		qualities[i] = peerQuality{peer: c.Peer, cost: cost, hasData: hasData}
	}

	// If no quality data, shuffle min-hop candidates for load balancing
	if !anyData {
		result := make([]PeerSender, len(minHopCandidates))
		perm := rand.Perm(len(minHopCandidates))
		for i, idx := range perm {
			result[i] = minHopCandidates[idx].Peer
		}
		return result
	}

	// Sort: peers with data first (by effectiveRTT), then peers without data
	var withData, withoutData []PeerSender
	for _, pq := range qualities {
		if pq.hasData {
			withData = append(withData, pq.peer)
		} else {
			withoutData = append(withoutData, pq.peer)
		}
	}

	// Sort withData by link cost (bubble sort for simplicity, list is small)
	for i := 0; i < len(withData); i++ {
		for j := i + 1; j < len(withData); j++ {
			costI, _ := linkCostForPeer(m, withData[i])
			costJ, _ := linkCostForPeer(m, withData[j])
			if costI > costJ {
				withData[i], withData[j] = withData[j], withData[i]
			}
		}
	}

	// Shuffle withoutData for load balancing
	rand.Shuffle(len(withoutData), func(i, j int) {
		withoutData[i], withoutData[j] = withoutData[j], withoutData[i]
	})

	return append(withData, withoutData...)
}

// linkCostForPeer computes the Dijkstra-consistent link cost for a peer's
// link (same linkCost metric, so first-hop link choice matches the path
// cost calculation). The RTT input is the queue-free 10-minute floor, not the
// live SRTT: a link must not get more expensive because it is carrying traffic.
func linkCostForPeer(m *MeshManager, peer PeerSender) (cost float64, hasData bool) {
	quality := m.qualityTracker.Get(peer.GetNodeID(), peer.GetLocalSeq())
	rtt, loss, confidence := quality.RoutingStats()
	retrans, _ := quality.RetransRate()
	if rtt <= 0 {
		return 0, false
	}
	// dropRate is our own egress queue shedding under load, not a property of
	// the path. Feeding it into cost makes a busy link punish itself — the
	// load→cost feedback that caused topology oscillation.
	return linkCost(float64(rtt)/float64(time.Millisecond), loss, retrans, 0, confidence), true
}

// getHopForPeer returns the hop count for a selected peer from the candidates list.
func (m *MeshManager) getHopForPeer(candidates []PeerWithHop, peer PeerSender) int {
	for _, c := range candidates {
		if c.Peer == peer {
			return c.Hop
		}
	}
	return 0
}

// BuildGossipInfo builds the current gossip content (used for hello messages).
// It mirrors the periodic flood: our own LSA plus every stored LSA, without
// per-peer split horizon. Flat Routes/DomainSuffixes are emitted for the hello
// frame's legacy consumers; ClaimedSubnets carries the authoritative
// per-origin form.
func (m *MeshManager) BuildGossipInfo() *GossipInfo {
	allPeers := m.topology.GetAllPeers()

	m.mu.RLock()
	advertise := make([]string, len(m.advertise))
	copy(advertise, m.advertise)
	domainSuffixes := make([]string, len(m.domainSuffixes))
	copy(domainSuffixes, m.domainSuffixes)
	m.mu.RUnlock()

	own := m.buildOwnLSA(allPeers, advertise, domainSuffixes)
	// bootstrap 全量同步同样走内容驱动版本（内容未变复用版本号）。
	m.resolveOwnLSAVersion(&own)
	// LSA 原始作者签名 + 证书自举（设计 §7）：v3 恒签，带 capacity 时另签 v4。
	if id := identity.Current(); id != nil {
		if err := SignTopologyLSA(id.Certificate.PrivateKey, &own); err != nil {
			util.LogModuleWarn("mesh", "sign own LSA (bootstrap): %v", err)
		}
	}

	lsas := m.topology.GetLSAs()
	claims := make([]GossipClaimedSubnet, 0, len(lsas)+1)
	claims = append(claims, own)

	routes := make([]GossipRoute, 0, len(own.Routes))
	for _, r := range own.Routes {
		routes = append(routes, GossipRoute{Prefix: r, NodeID: m.nodeID})
	}
	ds := make([]GossipDomainSuffix, 0, len(own.Domains))
	for _, s := range own.Domains {
		ds = append(ds, GossipDomainSuffix{Suffix: s, NodeID: m.nodeID})
	}

	for _, l := range lsas {
		if l.Origin == "" || l.Origin == m.nodeID {
			continue
		}
		claims = append(claims, GossipClaimedSubnet{
			Subnet:    l.Subnet,
			NodeID:    l.Origin,
			Version:   l.Version,
			Hop:       1,
			Neighbors: l.Neighbors,
			Routes:    l.Routes,
			Domains:   l.Domains,
			Caps:      l.Caps,
			SignedV3:  l.SignedV3,
			SigV3:     l.SigV3,
			SignedV4:  l.SignedV4,
			SigV4:     l.SigV4,
		})
		for _, r := range l.Routes {
			if _, canon, ok := canonicalCIDR(r); ok {
				routes = append(routes, GossipRoute{Prefix: canon, NodeID: l.Origin})
			}
		}
		for _, s := range l.Domains {
			ds = append(ds, GossipDomainSuffix{Suffix: s, NodeID: l.Origin})
		}
	}

	info := &GossipInfo{
		DomainSuffixes: ds,
		Routes:         routes,
		ClaimedSubnets: claims,
		Digests:        m.topologyDigests(own.Version),
	}
	if id := identity.Current(); id != nil && len(id.Certificate.Certificate) > 0 {
		info.Cert = id.Certificate.Certificate[0]
	}
	// Bootstrap 只带目录摘要；新对端按需拉取，旧对端由后续兼容洪泛补齐。
	info.CertDigests = m.topology.CertDigests()
	if rl := m.topology.GetRoster(); rl != nil && rl.Roster != nil {
		info.Rosters = []RosterLSA{*rl.Roster}
	}
	if pl := m.topology.GetPolicy(); pl != nil && pl.Policy != nil {
		info.Policies = []PolicyLSA{*pl.Policy}
	}
	return info
}

// BuildGossipBootstrap builds the Phase 2 digest-only adjacency bootstrap:
// this node's own LSA plus the full LSDB digest vector and trust material.
// Other nodes' LSAs are deliberately omitted; the peer reconciles its LSDB
// through Digests + FrameGossipPull (OSPF DBD/LSR-style). Full LSDB remains
// available through BuildGossipInfo for receivers and legacy/test senders.
//
// See docs/plans/mesh-gossip-phase2-digest-bootstrap.md.
func (m *MeshManager) BuildGossipBootstrap() *GossipInfo {
	allPeers := m.topology.GetAllPeers()

	m.mu.RLock()
	advertise := make([]string, len(m.advertise))
	copy(advertise, m.advertise)
	domainSuffixes := make([]string, len(m.domainSuffixes))
	copy(domainSuffixes, m.domainSuffixes)
	m.mu.RUnlock()

	own := m.buildOwnLSA(allPeers, advertise, domainSuffixes)
	m.resolveOwnLSAVersion(&own)
	if id := identity.Current(); id != nil {
		if err := SignTopologyLSA(id.Certificate.PrivateKey, &own); err != nil {
			util.LogModuleWarn("mesh", "sign own LSA (bootstrap digest): %v", err)
		}
	}

	info := &GossipInfo{
		ClaimedSubnets: []GossipClaimedSubnet{own},
		Digests:        m.topologyDigests(own.Version),
	}
	if id := identity.Current(); id != nil && len(id.Certificate.Certificate) > 0 {
		info.Cert = id.Certificate.Certificate[0]
	}
	info.CertDigests = m.topology.CertDigests()
	if rl := m.topology.GetRoster(); rl != nil && rl.Roster != nil {
		info.Rosters = []RosterLSA{*rl.Roster}
	}
	if pl := m.topology.GetPolicy(); pl != nil && pl.Policy != nil {
		info.Policies = []PolicyLSA{*pl.Policy}
	}
	return info
}

// LinkQualityInfo represents a link in the topology graph.
type LinkQualityInfo struct {
	From      string   // source node ID
	To        string   // target node ID
	LinkNIC   *LinkNIC // LinkNIC for direct links (nil for relayed)
	LocalSeq  uint16   // local sequence number
	RemoteSeq uint16   // remote sequence number
	SRTT      float64  // smoothed RTT in milliseconds
	LossRate  float64  // loss rate (0.0-1.0)
	Jitter    float64  // jitter in milliseconds
	Cost      float64  // link cost = SRTT / max(1-LossRate, 0.01) / confidence
	// LegMTU is the declared underlay path MTU of this edge's direction
	// (0 = undeclared/unconstrained).
	LegMTU uint16
	// CapacityBps is the directional delivered throughput of this edge
	// (0 = unknown). It is a tie-break/owner-selection input only; SPF cost
	// stays latency/loss based so load never feeds back into routes.
	CapacityBps uint64
}

// TopologyGraph represents the global topology with link qualities.
type TopologyGraph struct {
	Nodes map[string]bool                          // all nodes
	Edges map[string]map[string][]*LinkQualityInfo // from -> to -> links (multiple links supported)
}

// buildTopologyGraph builds the global link-state graph: our own direct links
// (which carry the first-hop LinkNIC and live quality) plus every stored LSA's
// declared links. Staleness is handled by the LSA version/expiry mechanism, so
// there is no separate mutual-validation pass: if an origin stops refreshing,
// its LSA (and every edge it declared) disappears after LSATTL.
func (m *MeshManager) buildTopologyGraph(allPeers []*PeerInfo, lsas []*NodeLSA) *TopologyGraph {
	graph := &TopologyGraph{
		Nodes: make(map[string]bool),
		Edges: make(map[string]map[string][]*LinkQualityInfo),
	}

	// Add own links (direct neighbors)
	selfID := m.nodeID
	graph.Nodes[selfID] = true
	for _, peer := range allPeers {
		if peer.Sender == nil {
			continue
		}
		neighborID := peer.NodeID()
		if neighborID == selfID {
			continue
		}
		graph.Nodes[neighborID] = true

		// A peer whose session already ended must not contribute an edge: the
		// async cleanup may not have unregistered it yet, and routing into its
		// closed LinkNIC black-holes packets until the next recompute.
		if nic := peer.Sender.GetLinkNIC(); nic == nil || nic.IsClosed() {
			continue
		}

		localSeq := peer.Sender.GetLocalSeq()
		remoteSeq := peer.Sender.GetRemoteSeq()

		link := &LinkQualityInfo{
			From:      selfID,
			To:        neighborID,
			LinkNIC:   peer.Sender.GetLinkNIC(), // Direct link has LinkNIC (design §5.6)
			LocalSeq:  localSeq,
			RemoteSeq: remoteSeq,
			LegMTU:    peer.Sender.GetLinkNIC().LegMTU(),
		}
		if m.qualityTracker != nil {
			quality := m.qualityTracker.Get(neighborID, localSeq)
			avgRTT, lossRate, jitterVal, _ := quality.StatsWithConfidence()
			link.SRTT = float64(avgRTT) / float64(time.Millisecond) // Preserve sub-millisecond precision
			link.LossRate = lossRate
			link.Jitter = jitterVal
			// Routing cost MUST be the value this origin floods. Peers consume
			// the quantized/deadbanded Cost from the LSA; using the raw local
			// measurement here made our view of the same link differ from every
			// other node's view, so SPF results could disagree and form loops.
			raw, hasData := linkCostForPeer(m, peer.Sender)
			link.Cost = 1000
			if adv := quality.AdvertisedCost(raw, hasData); adv > 0 {
				link.Cost = float64(adv)
			}
			link.CapacityBps = quality.CapacityStats()
		} else {
			link.Cost = 1000
		}

		if graph.Edges[selfID] == nil {
			graph.Edges[selfID] = make(map[string][]*LinkQualityInfo)
		}
		// Append link (support multiple links)
		graph.Edges[selfID][neighborID] = append(graph.Edges[selfID][neighborID], link)
	}

	// Extract links from every stored LSA. Each origin is the only authority
	// for its own links; an origin that stops refreshing is pruned, which
	// removes its edges from the graph in the same step.
	for _, lsa := range lsas {
		fromNode := lsa.Origin
		if fromNode == "" || fromNode == selfID {
			continue
		}

		graph.Nodes[fromNode] = true

		for _, neighbor := range lsa.Neighbors {
			toNode := neighbor.NodeID
			if toNode == "" || toNode == fromNode {
				continue
			}
			graph.Nodes[toNode] = true

			for _, gossipLink := range neighbor.Links {
				// 消费端（G3 修订）：新节点洪泛量化 Cost；旧节点洪泛原始
				// SRTT/loss（回退成本公式）；两者都缺省 → 无数据基线 1000。
				cost := 1000.0
				if gossipLink.Cost > 0 {
					cost = float64(gossipLink.Cost)
				} else if gossipLink.SRTT > 0 {
					cost = linkCost(gossipLink.SRTT, gossipLink.LossRate, gossipLink.RetransRate, gossipLink.DropRate, 1.0)
				}
				link := &LinkQualityInfo{
					From:      fromNode,
					To:        toNode,
					LocalSeq:  gossipLink.LocalSeq,
					RemoteSeq: gossipLink.RemoteSeq,
					SRTT:      gossipLink.SRTT,
					LossRate:  gossipLink.LossRate,
					LegMTU:    gossipLink.LegMTU,
					Cost:      cost,
					// Origin-measured outgoing capacity (0 = unknown / old node).
					CapacityBps: gossipLink.CapacityBps,
				}

				if graph.Edges[fromNode] == nil {
					graph.Edges[fromNode] = make(map[string][]*LinkQualityInfo)
				}
				// Append link (support multiple links)
				graph.Edges[fromNode][toNode] = append(graph.Edges[fromNode][toNode], link)
			}
		}
	}

	// Collapse the two directional declarations of every node pair into one
	// symmetric leg budget before routing reads the graph.
	graph.normaliseUndirectedLegMTU()
	// A capacity sample is only credible when its direction carried data-plane
	// bulk; p2p gates ACK-only directions to 0 (unknown). Merging the two
	// declarations therefore takes the slowest *credible* direction: when one
	// side only acknowledges, the data-carrying side wins instead of being
	// averaged down by an echo.
	graph.normaliseUndirectedCapacity()

	// Diagnostic: log final graph state
	if ForwardingTraceEnabled() {
		nodeList := make([]string, 0, len(graph.Nodes))
		for nodeID := range graph.Nodes {
			nodeList = append(nodeList, nodeID)
		}
		edgeCount := 0
		for _, neighbors := range graph.Edges {
			edgeCount += len(neighbors)
		}
		util.LogModuleDebug("mesh", "[MESH-TOPOLOGY] final graph: nodes=%d edges=%d nodeList=%v", len(graph.Nodes), edgeCount, nodeList)
	}

	return graph
}

// normaliseUndirectedLegMTU merges each node pair's two directional leg
// budgets into a single symmetric value and applies it to both directions.
//
// A leg's underlay path MTU is a physical property of the wire, so both
// directions ride the same path and share the same budget. Operators normally
// declare it on the active side only; the passive side's local peer then
// reports 0. Taking the minimum of the two declarations (0 = undeclared, never
// constrains) lets a transit node — and any third party whose path crosses the
// pair — see the real constraint from first-order gossip alone, without either
// side needing the other's config.
func (g *TopologyGraph) normaliseUndirectedLegMTU() {
	seen := make(map[[2]string]bool)
	for from, neighbors := range g.Edges {
		for to := range neighbors {
			a, b := from, to
			if a > b {
				a, b = b, a
			}
			key := [2]string{a, b}
			if seen[key] || a == b {
				continue
			}
			seen[key] = true

			merged := uint16(0)
			for _, l := range g.Edges[a][b] {
				merged = minPathMTU(merged, l.LegMTU)
			}
			for _, l := range g.Edges[b][a] {
				merged = minPathMTU(merged, l.LegMTU)
			}
			if merged == 0 {
				continue
			}
			for _, l := range g.Edges[a][b] {
				l.LegMTU = merged
			}
			for _, l := range g.Edges[b][a] {
				l.LegMTU = merged
			}
		}
	}
}

// normaliseUndirectedCapacity merges each node pair's two directional
// capacity measurements into one symmetric value, mirroring
// normaliseUndirectedLegMTU.
//
// The merge is the right place to combine directions because a target can be
// either downloaded from or uploaded to, and SPF walks only one of them. It is
// only safe because p2p reports an ACK-only direction as unmeasured: 0 never
// narrows a pair, so the data-carrying direction supplies the value. When both
// directions carried bulk, the slower one is the conservative estimate.
// 0 = unknown and never narrows a pair.
func (g *TopologyGraph) normaliseUndirectedCapacity() {
	seen := make(map[[2]string]bool)
	for from, neighbors := range g.Edges {
		for to := range neighbors {
			a, b := from, to
			if a > b {
				a, b = b, a
			}
			key := [2]string{a, b}
			if seen[key] || a == b {
				continue
			}
			seen[key] = true

			merged := uint64(0)
			for _, l := range g.Edges[a][b] {
				merged = minCapacity(merged, l.CapacityBps)
			}
			for _, l := range g.Edges[b][a] {
				merged = minCapacity(merged, l.CapacityBps)
			}
			if merged == 0 {
				continue
			}
			for _, l := range g.Edges[a][b] {
				l.CapacityBps = merged
			}
			for _, l := range g.Edges[b][a] {
				l.CapacityBps = merged
			}
		}
	}
}

// minCapacity combines two directional capacities where 0 means "unmeasured",
// i.e. no constraint. A measured edge always replaces an unknown one.
func minCapacity(a, b uint64) uint64 {
	if a == 0 {
		return b
	}
	if b == 0 || a < b {
		return a
	}
	return b
}

// linkCost computes the per-link cost (design: link_quality_v2 §A2/§B, revised
// 2026-12-12):
//
//	lossEff = 1 - (1-lossPing)·(1-retransRate)·(1-dropRate)
//	cost = RTTFloor / max(1-lossEff, 0.01) / confidence
//
// RTTFloor is the queue-free propagation baseline (10-minute minimum), not the
// instantaneous SRTT: queueing delay under this link's own bulk traffic must
// not raise its cost, or SPF abandons the carrier mid-flow and the reroute
// itself becomes the instability (observed gg→ylaio leg flapping). Congestion
// is handled by the transport (pacing); routing consumes only persistent loss.
// Dropped frames never reached the peer, so drop stays in the loss term.
// No unprobed sentinel — a fresh tracker carries the 100ms prior with
// confidence 0.1, yielding cost 1000.
func linkCost(rttMs, lossRate, retransRate, dropRate, confidence float64) float64 {
	lossEff := 1.0 - (1.0-lossRate)*(1.0-retransRate)*(1.0-dropRate)
	denom := 1.0 - lossEff
	if denom < 0.01 {
		denom = 0.01
	}
	if confidence <= 0 {
		confidence = 0.01
	}
	return rttMs / denom / confidence
}

const (
	// hopPenaltyMs compensates the hidden cost of each extra transit hop
	// (failure domain, relay queuing, blackhole probability) — Babel-style.
	hopPenaltyMs = 5.0
)

// dijkstraResult represents the result of Dijkstra's algorithm for a single destination.
type dijkstraResult struct {
	NextHop string   // next hop node ID
	LinkNIC *LinkNIC // LinkNIC for the first hop (direct link)
	Cost    float64  // total path cost
	// PathMTU is the minimum declared leg MTU along the path (0 = every edge
	// is undeclared, i.e. unconstrained).
	PathMTU uint16
	// CapacityBps is the path bottleneck capacity: the smallest measured edge
	// capacity along the path (0 = no edge on the path was measured).
	CapacityBps uint64
}

// dijkstra computes shortest paths from source to all other nodes.
// Returns a map: nodeID -> dijkstraResult.
func dijkstra(graph *TopologyGraph, source string) map[string]dijkstraResult {
	type nodeInfo struct {
		cost    float64
		nextHop string
		linkNIC *LinkNIC // LinkNIC for the first hop (direct link)
		pathMTU uint16   // min declared leg MTU along path (0 = unconstrained)
		pathCap uint64   // min measured edge capacity along path (0 = unknown)
		visited bool
	}

	nodes := make(map[string]*nodeInfo)
	for nodeID := range graph.Nodes {
		nodes[nodeID] = &nodeInfo{
			cost: 1e18, // infinity
		}
	}
	nodes[source].cost = 0

	for {
		// Find unvisited node with minimum cost
		var minNode string
		minCost := 1e18
		for nodeID, info := range nodes {
			if !info.visited && info.cost < minCost {
				minNode = nodeID
				minCost = info.cost
			}
		}

		if minNode == "" || minCost >= 1e18 {
			break // all reachable nodes visited
		}

		nodes[minNode].visited = true

		// Update neighbors' costs
		if neighbors, ok := graph.Edges[minNode]; ok {
			for toNode, links := range neighbors {
				if nodes[toNode].visited {
					continue
				}
				// Find the best link (lowest cost, then smallest localSeq for deterministic tie-breaking) among multiple links
				var bestCost float64 = 1e18
				var bestLink *LinkQualityInfo
				for _, link := range links {
					if link.Cost < bestCost || (link.Cost == bestCost && link.LocalSeq < bestLink.LocalSeq) {
						bestCost = link.Cost
						bestLink = link
					}
				}
				newCost := nodes[minNode].cost + bestCost + hopPenaltyMs

				// Determine next hop and LinkNIC
				var nextHop string
				var linkNIC *LinkNIC
				var pathMTU uint16
				var pathCap uint64
				if minNode == source {
					nextHop = toNode           // direct neighbor
					linkNIC = bestLink.LinkNIC // direct link has LinkNIC
					pathMTU = bestLink.LegMTU
					pathCap = bestLink.CapacityBps
				} else {
					nextHop = nodes[minNode].nextHop // inherit next hop
					linkNIC = nodes[minNode].linkNIC // inherit first hop's LinkNIC
					pathMTU = minPathMTU(nodes[minNode].pathMTU, bestLink.LegMTU)
					pathCap = minCapacity(nodes[minNode].pathCap, bestLink.CapacityBps)
				}

				// Update if better cost, or same cost with lexicographically smaller nextHop (deterministic tie-breaking)
				if newCost < nodes[toNode].cost || (newCost == nodes[toNode].cost && nextHop < nodes[toNode].nextHop) {
					nodes[toNode].cost = newCost
					nodes[toNode].nextHop = nextHop
					nodes[toNode].linkNIC = linkNIC
					nodes[toNode].pathMTU = pathMTU
					nodes[toNode].pathCap = pathCap
				}
			}
		}
	}

	// Build result
	result := make(map[string]dijkstraResult)
	for nodeID, info := range nodes {
		if nodeID != source && info.cost < 1e18 {
			result[nodeID] = dijkstraResult{
				NextHop:     info.nextHop,
				LinkNIC:     info.linkNIC,
				Cost:        info.cost,
				PathMTU:     info.pathMTU,
				CapacityBps: info.pathCap,
			}
		}
	}

	return result
}

// minPathMTU combines two leg budgets where 0 means "undeclared", i.e. no
// constraint. An undeclared edge never narrows a path.
func minPathMTU(a, b uint16) uint16 {
	if a == 0 {
		return b
	}
	if b == 0 || a < b {
		return a
	}
	return b
}

// edgeKey returns a canonical key for an edge between two nodes (sorted order).
func edgeKey(from, to string) string {
	return from + "|" + to
}

// containsStr checks if a string slice contains a specific string.
func containsStr(slice []string, s string) bool {
	for _, item := range slice {
		if item == s {
			return true
		}
	}
	return false
}

// containsNeighborNodeID checks if a GossipNeighbor slice contains a specific node ID.
func containsNeighborNodeID(slice []GossipNeighbor, nodeID string) bool {
	for _, item := range slice {
		if item.NodeID == nodeID {
			return true
		}
	}
	return false
}

// isLocalAddress checks if an IP is a local address on this node.
// This includes VIP, hostIP, GIP, EIP, and any OS-level local IPs.
func (m *MeshManager) isLocalAddress(ip net.IP) bool {
	// Check if it's the VIP
	if m.vip != nil && m.vip.Equal(ip) {
		return true
	}
	// Check if it's the hostIP (subnet + 2)
	if m.subnet != nil {
		hostIP := make(net.IP, 4)
		copy(hostIP, m.subnet.IP)
		hostIP[3] = hostIP[3] + 2
		if hostIP.Equal(ip) {
			return true
		}
		// Check if it's the GIP (subnet + 3)
		gip := make(net.IP, 4)
		copy(gip, m.subnet.IP)
		gip[3] = gip[3] + 3
		if gip.Equal(ip) {
			return true
		}
		// Check if it's the EIP (subnet + 4)
		eip := make(net.IP, 4)
		copy(eip, m.subnet.IP)
		eip[3] = eip[3] + 4
		if eip.Equal(ip) {
			return true
		}
	}
	// Check if it's the local EIP from ipipTunnel
	if m.ipipTunnel != nil {
		localEIP := m.ipipTunnel.GetLocalEIP()
		if localEIP != nil && localEIP.Equal(ip) {
			return true
		}
	}
	// TODO: Check OS-level local IPs if needed
	// For now, we rely on the fact that 198.51.100.2 is configured as a local IP on VM
	// and the netstack will handle local delivery via RouteSelector Branch 4
	return false
}

// getNetStack returns the Netstack instance.
func (m *MeshManager) getNetStack() *Netstack {
	return m.netstack
}
