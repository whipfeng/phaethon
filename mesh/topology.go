package mesh

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"phaethon/db"
	"phaethon/identity"
	"phaethon/util"
)

// PeerDomainSuffixEntry represents a domain suffix announced by a node,
// referencing the owner. Built from the LSDB for the admin view.
type PeerDomainSuffixEntry struct {
	Suffix string
	NodeID string // domain suffix owner
}

// PeerClaimedSubnetEntry is one origin's topology LSA as exposed in the admin
// per-peer view. It is built from the LSDB, never from a single frame. Hop is
// only the handshake marker carried on the wire (0 = the entry's own origin is
// this direct peer, 1 = relayed); it is NOT a distance and is never used for
// routing.
type PeerClaimedSubnetEntry struct {
	Subnet    *net.IPNet
	SubnetStr string
	NodeID    string
	Version   uint64
	Hop       int              // 0 = sender's own LSA, 1 = relayed
	Neighbors []GossipNeighbor // origin's direct neighbors with link quality
}

// summarizeNeighbors renders neighbor node IDs plus their link seq pairs, so a
// log line shows whether a claim carried the link we are looking for.
func summarizeNeighbors(nbrs []GossipNeighbor) string {
	parts := make([]string, 0, len(nbrs))
	for _, n := range nbrs {
		seqs := make([]string, 0, len(n.Links))
		for _, l := range n.Links {
			seqs = append(seqs, fmt.Sprintf("%d/%d", l.LocalSeq, l.RemoteSeq))
		}
		parts = append(parts, fmt.Sprintf("%s(%s)", n.NodeID, strings.Join(seqs, ",")))
	}
	return strings.Join(parts, " ")
}

// summarizeGossipClaims renders outbound claims for logging.
func summarizeGossipClaims(claims []GossipClaimedSubnet) string {
	if len(claims) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(claims))
	for _, c := range claims {
		parts = append(parts, fmt.Sprintf("%s@%s(v%d){%s}",
			c.NodeID, c.Subnet, c.Version, summarizeNeighbors(c.Neighbors)))
	}
	return strings.Join(parts, " ")
}

// PeerInfo is the per-link adjacency state. It deliberately holds no LSA
// content (subnet/routes/domains/claims): those are per-origin facts owned by
// the LSDB. Partial sync frames (digest push / pull responses) therefore
// cannot corrupt a neighbor's address view.
type PeerInfo struct {
	Sender   PeerSender
	LastSeen time.Time
}

// NodeID returns the peer's node ID via its Sender.
func (p *PeerInfo) NodeID() string {
	if p.Sender == nil {
		return ""
	}
	return p.Sender.GetNodeID()
}

// GossipRoute is a serializable route entry referencing the owner node.
type GossipRoute struct {
	Prefix string `json:"prefix"`
	NodeID string `json:"nodeId"` // route owner
}

// GossipDomainSuffix is a serializable domain suffix entry referencing the owner node.
type GossipDomainSuffix struct {
	Suffix string `json:"suffix"`
	NodeID string `json:"nodeId"` // domain suffix owner
}

// GossipLink represents a single link with quality metrics.
type GossipLink struct {
	LocalSeq     uint16  `json:"localSeq"`               // 本端声明的 seq
	RemoteSeq    uint16  `json:"remoteSeq"`              // 对端声明的 seq
	FriendlyName string  `json:"friendlyName,omitempty"` // 友好名称（代理名，仅展示）
	SRTT         float64 `json:"srtt,omitempty"`         // 量化 RTT 展示快照 (ms)，不独立驱动版本
	LossRate     float64 `json:"lossRate,omitempty"`     // 量化 ACK 丢包展示快照 (0.0-1.0)
	Jitter       float64 `json:"jitter,omitempty"`       // 抖动 (ms)
	DropRate     float64 `json:"dropRate,omitempty"`     // 本机出向队列丢包率 (0.0-1.0, Phase B)
	SojournMs    float64 `json:"sojournMs,omitempty"`    // 排队时延 EMA (ms, Phase B)
	// Carrier TCP retransmission rate (link-level, all inner protocols share
	// it). Omitted by nodes without TCP_INFO; receivers fall back to loss/drop.
	RetransRate float64 `json:"retransRate,omitempty"`
	// Cost is the origin's quantized Dijkstra link cost for this link's
	// OUTGOING direction (gossip v2 G3 修订: OSPF 风格 metric 洪泛——origin
	// 本地实测后量化 + 15% 迟滞，仅跨档才 bump LSA 版本)。0 = 未测量，
	// 消费端回退：旧节点原始 SRTT/loss > 旧链路成本公式 > 无数据基线 1000。
	Cost uint32 `json:"cost,omitempty"`
	// LegMTU is the origin's declared underlay path MTU for this link's
	// outbound direction (0/omitted = undeclared). Relayed verbatim; the
	// origin is its only authority.
	LegMTU uint16 `json:"legMtu,omitempty"`
	// CapacityBps is the origin's measured delivered throughput for this
	// link's OUTGOING direction in bytes/s (0/omitted = unknown). It is a
	// windowed peak of ACKed bytes, not an instantaneous rate, so it does not
	// couple queueing load into routing cost (see docs/plans/mesh-link-capacity-routing.md).
	CapacityBps uint64 `json:"capacityBps,omitempty"`
}

// GossipNeighbor represents a direct neighbor with multiple links.
type GossipNeighbor struct {
	NodeID string       `json:"nodeId"`          // neighbor node ID
	Links  []GossipLink `json:"links,omitempty"` // links to this neighbor
}

// GossipClaimedSubnet is one origin's link-state advertisement, flooded
// verbatim across the mesh. Version is bumped by the origin on every issuance;
// receivers keep only the highest version per NodeID and forward it unchanged.
// Hop is not a distance — 0 marks the sender's own advertisement (the P2P
// handshake marker), 1 marks a relayed one.
type GossipClaimedSubnet struct {
	Subnet    string           `json:"subnet"`
	NodeID    string           `json:"nodeId"`              // origin node ID
	Version   uint64           `json:"version"`             // origin LSA version
	Hop       int              `json:"hop,omitempty"`       // 0 = sender's own LSA, else relayed
	Neighbors []GossipNeighbor `json:"neighbors,omitempty"` // origin's direct neighbors
	Routes    []string         `json:"routes,omitempty"`    // non-mesh prefixes owned by origin
	Domains   []string         `json:"domains,omitempty"`   // domain suffixes owned by origin
	// SignedV3 是 v3 签名父字段（规范化 JSON blob），SigV3 覆盖它。
	// 转发者必须原样保留 SignedV3；接收方只接受通过 v3 验签的 LSA。
	SignedV3 json.RawMessage `json:"signedV3,omitempty"`
	SigV3    []byte          `json:"sigV3,omitempty"`
	// SignedV4/SigV4 是携带链路能力（capacityBps）的 v4 签名父字段。不带
	// capacity 的 LSA 不产生 v4；转发者原样保留。旧节点忽略这两个字段，
	// 只用 SignedV3 验签。
	SignedV4 json.RawMessage `json:"signedV4,omitempty"`
	SigV4    []byte          `json:"sigV4,omitempty"`
	// Caps 是发送方声明的节点能力（非签名，只用于传输格式选择，不参与
	// SignedV3）。旧节点忽略；伪造该字段最多导致格式选择错误/建链失败。
	Caps []string `json:"caps,omitempty"`
}

// GossipTopologyEdge represents a topology edge in gossip messages.
type GossipTopologyEdge struct {
	NodeID   string `json:"nodeId"`   // edge source
	Neighbor string `json:"neighbor"` // edge target
}

// P2PProtocolVersion is the current P2P protocol version, carried in every
// GossipInfo frame (gossip has no separate hello in v8, so the version and
// link Seq travel with the periodic broadcast).
// Bump when making incompatible changes to the P2P frame protocol.
// Version 9: GossipLink changed from linkId to localSeq+remoteSeq fields,
// link identification now based on seq pair matching instead of combined linkId.
// Version 10: v8 simplified control plane formal release - hello/ack frames removed
// (peer registration, version check, and Seq negotiation moved into the first gossip
// frame per design §5.3), ping/pong active link probing, mandatory version negotiation
// (mismatch = disconnect + Warn). Number skips 9 because v9 is already deployed with
// a different GossipLink wire format; reusing 9 would make old nodes accept new peers.
// Version 11: link-state rewrite. The distance-vector hop field is gone: every
// node originates one LSA (Origin+Version+Neighbors+Routes+Domains), LSAs are
// flooded verbatim, and an origin that stops refreshing is forgotten after
// LSATTL. v10 peers keep incrementing hops and cannot interop.
const P2PProtocolVersion = 11

// P2PProtocolVersionMin is the oldest protocol this build accepts. Peers in
// [min, current] negotiate down to the lower version (D25); peers below the
// minimum only fail the current attempt — they keep being probed and
// reconnected, so an upgrade on either side recovers automatically.
const P2PProtocolVersionMin = 11

// LSATTL is how long a heard link-state advertisement is kept without a
// refresh. An origin that stops refreshing (crash, partition) is forgotten
// after this window instead of lingering forever behind a circular relay.
const LSATTL = 45 * time.Second

// Capability names advertised in hello/gossip (D25). Optional features are
// enabled per peer from the intersection of both sides' capability sets.
const (
	// CapabilityStripe means the peer supports dynamic extra data lanes
	// (StripeAttach / FrameLaneAck).
	CapabilityStripe = "stripe"
	// CapabilityMTUBudget means the peer understands GossipLink.LegMTU and
	// per-path inner budgets. It is advertised for observability only: the
	// field is self-describing, so a declaration is honoured regardless.
	CapabilityMTUBudget = "mtu-budget"
	// CapabilityMTUProbe means the peer implements the DPLPMTUD probe frames
	// (FramePathProbe / FramePathProbeAck, design §12). Probing is enabled on a
	// leg only when both ends advertise it.
	CapabilityMTUProbe = "mtu-probe"
	// CapabilityLinkSignal means the peer consumes per-link FSM signalling from
	// the dedicated FrameLinkSignal frame（gossip v2 拆帧，设计 §3/§4.0）。
	// 双方声明后：FSM 只认 Signal 帧，gossip 内嵌信令字段停止消费
	// （保留发送兼容字段直至全网 v12）。
	CapabilityLinkSignal = "link-signal"
	// CapabilityCertSync means the peer supports digest/request certificate
	// distribution instead of full per-frame bundles.
	CapabilityCertSync = "cert-sync-v1"
	// CapabilityGossipIncremental means the peer can reconstruct the LSDB from
	// bootstrap + incremental UPDATE frames and repair gaps via Digests/pull.
	// Only peers declaring it receive event-driven incremental floods; others
	// keep receiving the full LSDB.
	CapabilityGossipIncremental = "gossip-incremental-v1"
	// CapabilityE2EPlaintextBootstrap is a NODE capability (advertised in the
	// topology LSA, not the link hello): the node can receive plaintext
	// bootstrap frames on the E2E envelope instead of legacy IPIP.
	CapabilityE2EPlaintextBootstrap = "e2e-bootstrap-plaintext-v1"
)

// CertDigest is an unauthenticated cache hint; the DER itself is still checked
// against CA, CN and roster before use.
type CertDigest struct {
	NodeID      string `json:"nodeId"`
	Fingerprint string `json:"fingerprint"`
}

type certRequestState struct {
	fingerprint string
	next        time.Time
}

// GossipInfo is the gossip payload exchanged between nodes.
// hello and gossip use the same structure; hello is a superset with Cmd and ProtocolVersion.
type GossipInfo struct {
	// Protocol fields (only used by hello)
	Cmd             string `json:"cmd,omitempty"`             // "hello" or "gossip"
	ProtocolVersion int    `json:"protocolVersion,omitempty"` // only in hello
	// MinProtocolVersion is the oldest version the sender accepts; capability
	// names let new features be enabled per peer (D25).
	MinProtocolVersion int      `json:"minProtocolVersion,omitempty"`
	Capabilities       []string `json:"capabilities,omitempty"`
	Seq                uint16   `json:"seq,omitempty"`          // 本端生成的序列号（hello 协商用）
	FriendlyName       string   `json:"friendlyName,omitempty"` // 友好名称（代理名，hello 协商用）

	// Topology information (both hello and gossip carry this)
	DomainSuffixes []GossipDomainSuffix  `json:"domainSuffixes,omitempty"`
	Routes         []GossipRoute         `json:"routes,omitempty"`
	ClaimedSubnets []GossipClaimedSubnet `json:"claimedSubnets,omitempty"`
	// TopologyEdges removed - topology expressed via ClaimedSubnets.Neighbors

	// UDP leg negotiation (per-link, docs/plans/p2p_udp_transport_design.md §3):
	// UDP=true declares this link supports the optional UDP data leg;
	// UDPPort echoes the allocated leg port (passive side, dst 0.0.0.0:P).
	UDP     bool `json:"udp,omitempty"`
	UDPPort int  `json:"udpPort,omitempty"`

	// MESH data leg (docs/plans/htunnel-p2p-control-data-planes.md §3.3):
	// Mesh=true means the sender accepts X-L POST/GET data legs on this link.
	// Only a BIND-base session advertises it; a WS-base session leaves it
	// false so the peer keeps data on the WS carrier. Optional: old peers
	// ignore it, absence reads as false.
	Mesh bool `json:"mesh,omitempty"`

	// LaneAck in-flight gating (per-link, docs/plans/mesh-control-isolation-
	// inflight-cap.md §3.2): gossip is the periodic fallback channel — every
	// declaration/report rides it, urgent threshold events use FrameLaneAck /
	// FrameLaneGauge. Lack declares this link supports LaneAck reporting;
	// WantTx/WantGauge declare what we want the peer to carry; LaneRx carries
	// our cumulative per-lane rx (only when the peer declared WantTx);
	// Gauge is our congestion gauge scaled 1-255 (only when WantGauge).
	Lack      bool           `json:"lack,omitempty"`
	WantTx    bool           `json:"wantTx,omitempty"`
	WantGauge bool           `json:"wantGauge,omitempty"`
	LaneRx    []GossipLaneRx `json:"laneRx,omitempty"`
	Gauge     int            `json:"gauge,omitempty"`

	// Digests 是发送方 LSDB 摘要（版本向量）：对端据此双向对账——本端更新的
	// LSA 单播推送，对端更新的经 FrameGossipPull 拉取（设计 §7）。旧节点忽略。
	Digests []LSADigest `json:"digests,omitempty"`

	// Rosters 是 type=LSATypeRoster 的名单 LSA 负载（CA 签名，设计 §8）。
	// 与拓扑载荷分字段编码；旧节点忽略未知字段。
	Rosters []RosterLSA `json:"rosters,omitempty"`

	// Policies 是 type=LSATypePolicy 的授权策略 LSA 负载（CA/授权方签名，
	// 设计 §8.1）。与 roster 同属慢变信任面，旧节点忽略未知字段。
	Policies []PolicyLSA `json:"policies,omitempty"`

	// Cert 是发送方的节点证书（DER）：随 gossip 分发，接收方经 CA 链验证 +
	// CN/名单核对后入证书缓存，供 LSA 验签使用（设计 §7 证书自举）。
	Cert []byte `json:"cert,omitempty"`

	// Certs 是证书束（G3 修订 2026-12-08：证书自举的多跳补全）：本帧所含
	// LSA 各 origin 的节点证书 DER。原实现只携带发送者自己的证书（一跳），
	// 两跳以外 origin 的签名 LSA 在强制验签下永远无法验证（2026-12-08 全网
	// 事故根因）。接收方逐个经 CA 链 + CN/名单核对入库。
	Certs [][]byte `json:"certs,omitempty"`

	// CertDigests 是新-新节点的证书目录摘要；CertRequests 请求指定 origin
	// 的当前证书。响应复用 Certs，但只包含被请求的条目，不再每帧全量分发。
	CertDigests  []CertDigest `json:"certDigests,omitempty"`
	CertRequests []string     `json:"certRequests,omitempty"`

	// LegMTU 是本端对本链路的 path-mtu 直声明（gossip v2 拆帧后的信令子集
	// 字段，仅 FrameLinkSignal 携带）：0 = 未声明/撤销。
	LegMTU uint16 `json:"legMtu,omitempty"`
}

// GossipLaneRx is one lane's cumulative rx bytes in the LaneAck gossip
// fallback (laneID + count; the urgent FrameLaneAck uses a binary encoding).
type GossipLaneRx struct {
	ID uint32 `json:"id"`
	Rx uint64 `json:"rx"`
}

// NodeLSA is the authoritative link-state advertisement for one origin, kept
// by every node that has heard it. Only the origin issues new versions; a
// relayed copy keeps the origin's version and never refreshes LastSeen. That
// is what lets an origin disappear (crash, partition) after LSATTL instead of
// being kept alive by a circular relay.
//
// Type 字段把 LSA 按负载分类（设计 §7）：不同类型共享同一条洪泛/对账/老化
// 管线，但签名者与老化策略各自声明（lsaAges / lsaSigner）。
type NodeLSA struct {
	Type      uint8 // LSATypeTopology（缺省 0 兼容旧载荷）等
	Origin    string
	Version   uint64
	Subnet    string
	Neighbors []GossipNeighbor
	Routes    []string
	Domains   []string
	LastSeen  time.Time

	// Caps 是 origin 声明的节点能力（非签名，见 GossipClaimedSubnet.Caps）。
	Caps []string

	// Roster 是 type=LSATypeRoster 的负载：CA 签发的 nodeID→指纹名单。
	Roster *RosterLSA
	// Policy 是 type=LSATypePolicy 的负载：CA/授权方签发的 nodeID→可宣告集合。
	Policy *PolicyLSA

	// SignedV3/SigV3 是 v3 签名父字段及其签名；V3Verified 表示本副本已通过
	// v3 端到端验签。relay 原样保留两者。
	SignedV3   json.RawMessage
	SigV3      []byte
	V3Verified bool
	// SignedV4/SigV4 是携带 capacity 的签名父字段；relay 原样保留。
	SignedV4 json.RawMessage
	SigV4    []byte
	// V4Verified 表示本副本通过 v4 验签（capacity 已在签名覆盖范围内）。
	V4Verified bool

	// rev 是本条 LSA 最近一次入表/更新时的 Topology.lsaRev 快照，供增量洪泛
	// （ChangedSince）判断"该条目是否已经广播过"。
	rev uint64
	// subnetNet 是 Subnet 的解析缓存，入表时固定、只读；GetEIPForNode 等热
	// 路径据此避免每次重新解析 CIDR。
	subnetNet *net.IPNet

	// Unverified 标记（设计 §10 步二）：optional 混跑期接受的无签名/无法验签
	// LSA。required 模式（S9）将拒绝此类 LSA；观测口径见 UnverifiedOrigins。
	Unverified bool

	// via is the direct peer that delivered this version ("" for our own LSA).
	// It is used as split horizon: the copy is not sent straight back.
	via string
}

// LSA 类型常量（设计 §7）。0 读取为拓扑类型，兼容旧载荷/旧测试。
const (
	LSATypeTopology uint8 = 0x01 // 拓扑通告：origin 节点私钥签名（S6），TTL 老化
	LSATypeRoster   uint8 = 0x02 // CA 名单：离线 CA 签名，无 TTL（显式吊销 + epoch）
	LSATypePolicy   uint8 = 0x03 // 授权策略：CA/授权方签名，无 TTL（epoch 单调）
)

// RosterOrigin 名单 LSA 的固定 origin：全网唯一信任锚（离线 CA）。
const RosterOrigin = "mesh-ca"

// PolicyOrigin 策略 LSA 的固定 origin。当前与名单共用离线 CA 信任锚；
// 将来若引入在线授权方，只需换 signer/origin，不影响 LSA 管线。
const PolicyOrigin = "mesh-ca"

// lsaKey 是 LSDB 的存储键：(类型, origin)。同一 origin 的拓扑与名单互不覆盖。
type lsaKey struct {
	typ    uint8
	origin string
}

func lsaKeyOf(l *NodeLSA) lsaKey {
	ty := l.Type
	if ty == 0 {
		ty = LSATypeTopology
	}
	return lsaKey{typ: ty, origin: l.Origin}
}

// lsaAges 报告该类型是否参与 TTL 老化。名单不老化：身份靠显式吊销 + epoch，
// "CA 消失"不应导致全网身份表蒸发（设计 §7 per-store 老化语义）。
func lsaAges(typ uint8) bool {
	return typ == LSATypeTopology || typ == 0
}

// 名单负载定义在 identity 包（mesh/tools/admin 三处共用，见 identity/roster.go），
// 这里保留类型别名以维持 mesh 包内既有引用。
type (
	RosterEntry = identity.RosterEntry
	RosterLSA   = identity.RosterLSA
	PolicyEntry = identity.PolicyEntry
	PolicyLSA   = identity.PolicyLSA
)

// Topology tracks mesh peers and the flooded link-state database.
type Topology struct {
	mu       sync.RWMutex
	peers    []*PeerInfo
	lsaTable map[lsaKey]*NodeLSA
	// lsaFloor is the highest pruned version per (type, origin). Without it a
	// frozen LSA could be resurrected by a peer that still holds it: the
	// receiver no longer has an entry, accepts the old version again, and the
	// two keep trading the same version forever. A version at or below the
	// floor is dead for good (a restarted origin issues wall-clock versions,
	// so its new incarnation is safely above the floor).
	lsaFloor map[lsaKey]uint64
	// selfID is this node's own ID. An advertisement whose origin is self is
	// never stored: our own LSA is authoritative and produced on demand.
	selfID string
	// certTable 缓存已通过校验的对端节点证书（nodeID → cert），供 LSA 验签。
	// 准入规则见 SetPeerCert：CA 链 + CN==nodeID + 名单指纹核对（若名单在场）。
	certTable map[string]*x509.Certificate
	// unverifiedWarned 记录已告警过的"接受未验签 LSA"来源，避免 15s 周期刷屏。
	unverifiedWarned map[string]bool
	// identityRequired：required 模式（设计 §10 步三）——无签名/无法验签的
	// 拓扑 LSA 一律拒绝，不再有 optional 的"接受+标记"通道。
	identityRequired bool
	// policyRequired：required 时，策略文档缺失或节点无授权条目 → 拓扑 LSA
	// 拒绝。optional 时仍按“有策略就执行、无条目则不放行任何路由”收敛。
	policyRequired bool
	// policyWarned 记录已告警过的策略丢弃来源/类型，避免 15s 周期刷屏。
	policyWarned map[string]bool
	// sigCache 验签结果缓存（gossip v2 G4）：键 = origin|version|签名指纹——
	// 同一 LSA 每 15s/60s 被重复收到，避免逐次 ECDSA 验签。签名变 → 键变。
	sigCache map[string]bool
	// certParseCache 证书解析缓存：DER sha256 → 证书（G4，消除每帧 x509 解析）。
	certParseCache map[string]*x509.Certificate
	// certRequested 防止目录摘要不一致时每个 gossip 周期重复拉取同一证书。
	certRequested map[string]certRequestState
	// lsaRev 是 LSDB 变更水位：每次条目入表/更新自增，条目记录入表时的值。
	// 增量洪泛据此只发送水位之后变化的 LSA（gossip 增量 Phase 1）。
	lsaRev uint64
}

// NewTopology creates an empty topology owned by selfID.
func NewTopology(selfID string) *Topology {
	t := &Topology{
		lsaTable:         make(map[lsaKey]*NodeLSA),
		lsaFloor:         make(map[lsaKey]uint64),
		certTable:        make(map[string]*x509.Certificate),
		unverifiedWarned: make(map[string]bool),
		policyWarned:     make(map[string]bool),
		sigCache:         make(map[string]bool),
		certParseCache:   make(map[string]*x509.Certificate),
		certRequested:    make(map[string]certRequestState),
		selfID:           selfID,
	}
	t.loadPersistedRosterLocked()
	t.loadPersistedPolicyLocked()
	t.loadPersistedCertsLocked()
	return t
}

// loadPersistedRosterLocked 从 DB 与 identity/roster.json 两个来源恢复名单，
// 取 epoch 更高的有效副本。后者是新节点首启（DB 为空）时 fail-closed 入网
// 所需的引导文件；已有 DB 的节点不依赖它。
func (t *Topology) loadPersistedRosterLocked() {
	id := identity.Current()
	if id == nil {
		return
	}
	caCerts := id.MessageTrustCAs()
	if len(caCerts) == 0 {
		return
	}
	var best *RosterLSA
	if db.IsInitialized() {
		if raw, err := db.GetMeshRoster(); err == nil && len(raw) > 0 {
			var r RosterLSA
			if json.Unmarshal(raw, &r) == nil && r.Epoch > 0 &&
				identity.VerifyRoster(&r, caCerts...) == nil && len(r.Entries) > 0 {
				best = &r
			}
		}
	}
	if id.Dir != "" {
		if r, err := identity.LoadRosterFile(id.Dir, caCerts...); err == nil {
			if best == nil || r.Epoch > best.Epoch {
				best = r
			}
		} else if !os.IsNotExist(err) {
			util.LogModuleWarn("mesh", "identity/roster.json ignored: %v", err)
		}
	}
	if best == nil {
		return
	}
	lsa := &NodeLSA{
		Type: LSATypeRoster, Origin: RosterOrigin, Version: best.Epoch, Roster: best,
	}
	t.lsaRev++
	lsa.rev = t.lsaRev
	t.lsaTable[lsaKey{typ: LSATypeRoster, origin: RosterOrigin}] = lsa
	if db.IsInitialized() {
		if raw, err := json.Marshal(best); err == nil {
			_ = db.PutMeshRoster(raw)
		}
	}
}

// loadPersistedPolicyLocked 同 roster：DB 与 identity/policy.json 取更高 epoch。
func (t *Topology) loadPersistedPolicyLocked() {
	id := identity.Current()
	if id == nil {
		return
	}
	caCerts := id.MessageTrustCAs()
	if len(caCerts) == 0 {
		return
	}
	best := loadBestPolicy(id, caCerts)
	if best == nil {
		return
	}
	lsa := &NodeLSA{
		Type: LSATypePolicy, Origin: PolicyOrigin, Version: best.Epoch, Policy: best,
	}
	t.lsaRev++
	lsa.rev = t.lsaRev
	t.lsaTable[lsaKey{typ: LSATypePolicy, origin: PolicyOrigin}] = lsa
	if db.IsInitialized() {
		if raw, err := json.Marshal(best); err == nil {
			_ = db.PutMeshPolicy(raw)
		}
	}
}

func (t *Topology) loadPersistedCertsLocked() {
	if !db.IsInitialized() || identity.Current() == nil {
		return
	}
	cached, err := db.ListNodeCertCache()
	if err != nil {
		return
	}
	for nodeID, der := range cached {
		if err := t.setPeerCertLocked(nodeID, der); err != nil {
			_ = db.DeleteNodeCertCache(nodeID)
		}
	}
}

// SetPeerCert 吸收对端分发的节点证书（设计 §7 证书自举）。准入规则：
//   - 本节点已部署身份：CA 链必须验证 + CN==nodeID；名单在场时指纹必须命中
//     （不在白名单的 nodeID 证书拒收——名单是身份的注册边界）；
//   - 未部署（optional 混跑）：无法验链，接受但告警（untrusted，S7 收敛）。
//   - 同 nodeID 证书变更（换证）：指纹以名单为准——名单未更新前拒收新证书，
//     防止"偷换证书绕过白名单"。
func (t *Topology) SetPeerCert(nodeID string, certDER []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.setPeerCertLocked(nodeID, certDER)
}

// setPeerCertLocked 是 SetPeerCert 的锁内变体（调用方已持 t.mu 写锁）。
func (t *Topology) setPeerCertLocked(nodeID string, certDER []byte) error {
	if nodeID == "" || len(certDER) == 0 {
		return fmt.Errorf("cert: nodeID/der empty")
	}
	// G4：DER sha256 → 证书解析缓存（同一证书重复分发不再逐次 x509.Parse）。
	fp := fmt.Sprintf("%x", sha256.Sum256(certDER))
	cert, cached := t.certParseCache[fp]
	if !cached {
		parsed, err := x509.ParseCertificate(certDER)
		if err != nil {
			return fmt.Errorf("cert parse: %w", err)
		}
		cert = parsed
		t.certParseCache[fp] = cert
	}
	if cert.Subject.CommonName != nodeID {
		return fmt.Errorf("cert CN %q != node %q", cert.Subject.CommonName, nodeID)
	}
	id := identity.Current()
	rosterLSA := t.lsaTable[lsaKey{typ: LSATypeRoster, origin: RosterOrigin}]
	if id == nil {
		util.LogModuleWarn("mesh", "peer cert %s accepted UNVERIFIED (identity/ 未部署, optional 混跑期)", nodeID)
		t.certTable[nodeID] = cert
		return nil
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: id.CACertPool}); err != nil {
		return fmt.Errorf("cert chain: %w", err)
	}
	if t.identityRequired && (rosterLSA == nil || rosterLSA.Roster == nil || len(rosterLSA.Roster.Entries) == 0) {
		return fmt.Errorf("required 模式缺少有效 roster，拒绝节点证书")
	}
	// 名单在场 → nodeID 必须在名单且指纹一致。同一 nodeID 允许多个指纹
	// 并存（换证灰度期旧证与新证同时有效），任一匹配即通过。
	if rosterLSA != nil && rosterLSA.Roster != nil && len(rosterLSA.Roster.Entries) > 0 {
		foundNode, foundFP := false, false
		for _, e := range rosterLSA.Roster.Entries {
			if !strings.EqualFold(e.NodeID, nodeID) {
				continue
			}
			foundNode = true
			if strings.EqualFold(e.Fingerprint, fp) {
				foundFP = true
				break
			}
		}
		if !foundFP {
			if foundNode {
				return fmt.Errorf("cert fingerprint mismatch for %s（名单 epoch %d）: 证书 %s 不在该 nodeID 的授权指纹中",
					nodeID, rosterLSA.Roster.Epoch, fp)
			}
			return fmt.Errorf("node %s 不在名单（epoch %d），证书拒收", nodeID, rosterLSA.Roster.Epoch)
		}
	}
	t.certTable[nodeID] = cert
	if db.IsInitialized() {
		_ = db.PutNodeCertCache(nodeID, certDER)
	}
	t.revalidateLSAsForOriginLocked(nodeID, cert)
	return nil
}

func (t *Topology) revalidateLSAsForOriginLocked(origin string, cert *x509.Certificate) {
	for key, l := range t.lsaTable {
		typ := key.typ
		if typ == 0 {
			typ = LSATypeTopology
		}
		if typ != LSATypeTopology || l.Origin != origin || l.V3Verified {
			continue
		}
		if (len(l.SigV3) == 0 || len(l.SignedV3) == 0) &&
			(len(l.SigV4) == 0 || len(l.SignedV4) == 0) {
			continue // 无签名：optional 保留 unverified，required 由开关清理
		}
		claim := GossipClaimedSubnet{
			NodeID: l.Origin, Version: l.Version, Subnet: l.Subnet,
			Neighbors: l.Neighbors, Routes: l.Routes, Domains: l.Domains,
			SignedV3: l.SignedV3, SigV3: l.SigV3,
			SignedV4: l.SignedV4, SigV4: l.SigV4,
		}
		if _, err := VerifyTopologyLSA(&claim, cert); err == nil {
			l.V3Verified = len(l.SigV3) > 0
			l.V4Verified = len(l.SigV4) > 0
			l.Unverified = false
			continue
		}
		// v3 在场但验签失败：不能保留为 unverified，清出并设 floor。
		if l.Version > t.lsaFloor[key] {
			t.lsaFloor[key] = l.Version
		}
		delete(t.lsaTable, key)
	}
}

// ReconcileCertsWithRoster evicts certificates that a newer roster no longer
// authorizes and invalidates their topology LSAs. It returns true when routes
// may have changed.
// PeerAuthorized reports whether a peer certificate fingerprint is authorized
// by the current CA-signed roster. In optional mode a missing roster keeps the
// legacy CA-only behavior; required mode fails closed.
func (t *Topology) PeerAuthorized(nodeID, fingerprint string) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	rosterLSA := t.lsaTable[lsaKey{typ: LSATypeRoster, origin: RosterOrigin}]
	if rosterLSA == nil || rosterLSA.Roster == nil || len(rosterLSA.Roster.Entries) == 0 {
		return !t.identityRequired
	}
	if nodeID == "" || fingerprint == "" {
		return false
	}
	for _, e := range rosterLSA.Roster.Entries {
		if strings.EqualFold(e.NodeID, nodeID) && strings.EqualFold(e.Fingerprint, fingerprint) {
			return true
		}
	}
	return false
}

func (t *Topology) ReconcileCertsWithRoster() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.reconcileCertsLocked()
}

func (t *Topology) evictCertLocked(nodeID string) bool {
	if _, ok := t.certTable[nodeID]; !ok {
		return false
	}
	delete(t.certTable, nodeID)
	if db.IsInitialized() {
		_ = db.DeleteNodeCertCache(nodeID)
	}
	for key, l := range t.lsaTable {
		typ := key.typ
		if typ == 0 {
			typ = LSATypeTopology
		}
		if typ != LSATypeTopology || l.Origin != nodeID {
			continue
		}
		if l.Version > t.lsaFloor[key] {
			t.lsaFloor[key] = l.Version
		}
		delete(t.lsaTable, key)
	}
	for key := range t.sigCache {
		if strings.Contains(key, "|"+nodeID+"|") {
			delete(t.sigCache, key)
		}
	}
	return true
}

func (t *Topology) reconcileCertsLocked() bool {
	rosterLSA := t.lsaTable[lsaKey{typ: LSATypeRoster, origin: RosterOrigin}]
	if identity.Current() == nil || rosterLSA == nil || rosterLSA.Roster == nil {
		// required 没有有效 roster 时不能继续信任任何缓存身份：fail closed。
		if !t.identityRequired {
			return false
		}
		changed := false
		for nodeID := range t.certTable {
			if t.evictCertLocked(nodeID) {
				changed = true
			}
		}
		for key, l := range t.lsaTable {
			typ := key.typ
			if typ == 0 {
				typ = LSATypeTopology
			}
			if typ != LSATypeTopology {
				continue
			}
			if l.Version > t.lsaFloor[key] {
				t.lsaFloor[key] = l.Version
			}
			delete(t.lsaTable, key)
			changed = true
		}
		return changed
	}
	allowed := make(map[string]map[string]bool, len(rosterLSA.Roster.Entries))
	for _, e := range rosterLSA.Roster.Entries {
		id := strings.ToLower(e.NodeID)
		if allowed[id] == nil {
			allowed[id] = make(map[string]bool)
		}
		allowed[id][strings.ToLower(e.Fingerprint)] = true
	}
	changed := false
	for nodeID, cert := range t.certTable {
		fp := certFingerprint(cert.Raw)
		if set, ok := allowed[strings.ToLower(nodeID)]; ok && set[strings.ToLower(fp)] {
			continue
		}
		if t.evictCertLocked(nodeID) {
			changed = true
		}
	}
	return changed
}

// setPeerCertFromDER validates and stores a certificate-bundle entry; the
// nodeID is taken from the certificate's CN (bundle entries are keyed by the
// origin, so the CN must match the LSA origin for the entry to be usable).
func (t *Topology) setPeerCertFromDER(der []byte) error {
	if len(der) == 0 {
		return fmt.Errorf("cert: empty der")
	}
	fp := fmt.Sprintf("%x", sha256.Sum256(der))
	cert, cached := t.certParseCache[fp]
	if !cached {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("cert parse: %w", err)
		}
		cert = parsed
		t.certParseCache[fp] = cert
	}
	return t.setPeerCertLocked(cert.Subject.CommonName, der)
}

// CertBundle returns the node certificates known for the given origins
// (multi-hop cert distribution, G3 修订). Missing entries are omitted; the
// caller prepends its own certificate.
func (t *Topology) CertBundle(origins []string) [][]byte {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([][]byte, 0, len(origins))
	seen := make(map[string]bool)
	for _, o := range origins {
		if o == "" || seen[o] {
			continue
		}
		seen[o] = true
		if c := t.certTable[o]; c != nil {
			out = append(out, c.Raw)
		}
	}
	return out
}

func certFingerprint(der []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(der))
}

func (t *Topology) certDigestsLocked() []CertDigest {
	out := make([]CertDigest, 0, len(t.certTable)+1)
	seen := make(map[string]bool)
	if id := identity.Current(); id != nil && len(id.Certificate.Certificate) > 0 {
		der := id.Certificate.Certificate[0]
		out = append(out, CertDigest{NodeID: id.NodeID, Fingerprint: certFingerprint(der)})
		seen[id.NodeID] = true
	}
	for nodeID, cert := range t.certTable {
		if seen[nodeID] || cert == nil {
			continue
		}
		out = append(out, CertDigest{NodeID: nodeID, Fingerprint: certFingerprint(cert.Raw)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].NodeID < out[j].NodeID })
	return out
}

// CertDigests exports cache hints for the current certificate directory.
func (t *Topology) CertDigests() []CertDigest {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.certDigestsLocked()
}

// CertsFor returns only the certificates explicitly requested by a peer.
func (t *Topology) CertsFor(nodeIDs []string) [][]byte {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([][]byte, 0, len(nodeIDs))
	seen := make(map[string]bool)
	total := 0
	for _, nodeID := range nodeIDs {
		if nodeID == "" || seen[nodeID] || len(out) >= 8 {
			continue
		}
		seen[nodeID] = true
		var der []byte
		if id := identity.Current(); id != nil && id.NodeID == nodeID && len(id.Certificate.Certificate) > 0 {
			der = id.Certificate.Certificate[0]
		} else if cert := t.certTable[nodeID]; cert != nil {
			der = cert.Raw
		}
		if len(der) == 0 || total+len(der) > 48<<10 {
			continue
		}
		total += len(der)
		out = append(out, der)
	}
	return out
}

// NoteCertDigests records directory hints and returns origins whose certificate
// should be pulled. Hints are unauthenticated; SetPeerCert still validates DER.
func (t *Topology) NoteCertDigests(digests []CertDigest, backoff time.Duration) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	current := make(map[string]string, len(t.certTable)+1)
	for nodeID, cert := range t.certTable {
		if cert != nil {
			current[nodeID] = certFingerprint(cert.Raw)
		}
	}
	if id := identity.Current(); id != nil && len(id.Certificate.Certificate) > 0 {
		current[id.NodeID] = certFingerprint(id.Certificate.Certificate[0])
	}
	var out []string
	for _, d := range digests {
		if d.NodeID == "" || d.NodeID == t.selfID || current[d.NodeID] == d.Fingerprint {
			continue
		}
		if st, ok := t.certRequested[d.NodeID]; ok && st.fingerprint == d.Fingerprint && now.Before(st.next) {
			continue
		}
		t.certRequested[d.NodeID] = certRequestState{fingerprint: d.Fingerprint, next: now.Add(backoff)}
		out = append(out, d.NodeID)
		if len(out) >= 16 {
			break
		}
	}
	return out
}

// PeerCert 返回缓存的 origin 证书（可能 nil：尚未收到其分发）。外部调用用；
// 持有 t.mu 的内部路径直接读 t.certTable。
func (t *Topology) PeerCert(nodeID string) *x509.Certificate {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.certTable[nodeID]
}

// SetIdentityRequired 设置 required 模式（设计 §10 步三）：无签名/无法验签的
// 拓扑 LSA 一律拒绝，不再有 optional 的"接受+标记"通道。
func (t *Topology) SetIdentityRequired(required bool) {
	t.mu.Lock()
	t.identityRequired = required
	if required {
		// 已进入 LSDB 的旧格式副本不会因开关翻转自动失效。清除并把版本写入
		// floor，阻止同版本旧副本在证书缺失窗口内被重新拉回。
		for key, l := range t.lsaTable {
			typ := key.typ
			if typ == 0 {
				typ = LSATypeTopology
			}
			if typ != LSATypeTopology || l.V3Verified {
				continue
			}
			if l.Version > t.lsaFloor[key] {
				t.lsaFloor[key] = l.Version
			}
			delete(t.lsaTable, key)
		}
		t.reconcileCertsLocked()
	}
	t.mu.Unlock()
}

// SignatureCoverage summarizes stored topology LSAs by verification level.
// v56 起只接受 v3：v2Only/v1Only 恒为 0，保留字段仅为兼容既有 admin 展示。
func (t *Topology) SignatureCoverage() map[string]interface{} {
	t.mu.RLock()
	defer t.mu.RUnlock()
	v3, unverified := 0, 0
	for key, l := range t.lsaTable {
		typ := key.typ
		if typ == 0 {
			typ = LSATypeTopology
		}
		if typ != LSATypeTopology || l == nil {
			continue
		}
		if l.V3Verified {
			v3++
		} else {
			unverified++
		}
	}
	v2Only, v1Only := 0, 0
	total := v3 + unverified
	pct := 0
	if total > 0 {
		pct = v3 * 100 / total
	}
	return map[string]interface{}{
		"v3": v3, "v2Only": v2Only, "v1Only": v1Only,
		"unverified": unverified, "total": total, "v3Percent": pct,
	}
}

// UnverifiedOrigins 返回当前 LSDB 中未验签 LSA 的 origin 列表（观测口径，
// 供 admin/diagnostics 展示 optional 混跑期的信任缺口）。
func (t *Topology) UnverifiedOrigins() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var out []string
	for key, l := range t.lsaTable {
		if key.typ == LSATypeTopology && l.Unverified {
			out = append(out, key.origin)
		}
	}
	sort.Strings(out)
	return out
}

// GetLSAs returns a snapshot of the link-state table (pointers are immutable
// once stored; callers must not mutate them).
func (t *Topology) GetLSAs() []*NodeLSA {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]*NodeLSA, 0, len(t.lsaTable))
	for _, l := range t.lsaTable {
		out = append(out, l)
	}
	return out
}

// GetLSA returns the stored topology advertisement for origin, or nil.
func (t *Topology) GetLSA(origin string) *NodeLSA {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.lsaTable[lsaKey{typ: LSATypeTopology, origin: origin}]
}

// GetRoster returns the current cert-roster LSA, or nil when unknown.
func (t *Topology) GetRoster() *NodeLSA {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.lsaTable[lsaKey{typ: LSATypeRoster, origin: RosterOrigin}]
}

// GetPolicy returns the current authorization-policy LSA, or nil when unknown.
func (t *Topology) GetPolicy() *NodeLSA {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.lsaTable[lsaKey{typ: LSATypePolicy, origin: PolicyOrigin}]
}

// PolicyFor returns the authorization entry for nodeID plus whether a policy
// document exists at all. The entry is a deep copy so callers can filter
// outside the topology lock. (nil, true) means the policy exists but this node
// has no authorization entry: deny-by-default for advertised routes/domains.
func (t *Topology) PolicyFor(nodeID string) (*PolicyEntry, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	pl := t.lsaTable[lsaKey{typ: LSATypePolicy, origin: PolicyOrigin}]
	if pl == nil || pl.Policy == nil {
		return nil, false
	}
	return pl.Policy.EntryFor(nodeID).Clone(), true
}

// SubnetOwner 是一个 nodeID 与其授权 mesh 子网的对应关系。
type SubnetOwner struct {
	NodeID string
	Subnet *net.IPNet
}

// AuthorizedSubnets 返回全部已知的 mesh 子网归属：policy 条目优先，
// 未被 policy 覆盖的 origin 用其 LSA Subnet 兜底（optional 混跑）。
// 用于防止 prefix 宣告覆盖/重叠他人的 mesh 子网。
func (t *Topology) AuthorizedSubnets() []SubnetOwner {
	t.mu.RLock()
	defer t.mu.RUnlock()
	seen := make(map[string]bool)
	out := make([]SubnetOwner, 0, len(t.lsaTable))
	if pl := t.lsaTable[lsaKey{typ: LSATypePolicy, origin: PolicyOrigin}]; pl != nil && pl.Policy != nil {
		for _, e := range pl.Policy.Entries {
			if _, n, err := net.ParseCIDR(e.Subnet); err == nil {
				out = append(out, SubnetOwner{NodeID: e.NodeID, Subnet: n})
				seen[strings.ToLower(e.NodeID)] = true
			}
		}
	}
	for key, l := range t.lsaTable {
		typ := key.typ
		if typ == 0 {
			typ = LSATypeTopology
		}
		if typ != LSATypeTopology || l == nil || l.Subnet == "" {
			continue
		}
		if seen[strings.ToLower(l.Origin)] {
			continue
		}
		if _, n, err := net.ParseCIDR(l.Subnet); err == nil {
			out = append(out, SubnetOwner{NodeID: l.Origin, Subnet: n})
		}
	}
	return out
}

// cidrOverlap 判断两个 CIDR 是否重叠。IP 前缀要么不相交，要么一个包含
// 另一个，因此检查双方网络地址是否落在对方范围内即可。
func cidrOverlap(a, b *net.IPNet) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Contains(b.IP) || b.Contains(a.IP)
}

// checkSubnetOverlapLocked 拒绝“宣告的 subnet 与另一节点子网重叠”的 LSA。
// 这是 mesh 地址归属的硬不变量：policy 允许不同节点 subnet 唯一，LSA 不得
// 用重叠 subnet 抢占。调用方持有 t.mu。
func (t *Topology) checkSubnetOverlapLocked(origin, subnet string) error {
	_, n, err := net.ParseCIDR(subnet)
	if err != nil {
		return fmt.Errorf("subnet %q 非法", subnet)
	}
	pl := t.lsaTable[lsaKey{typ: LSATypePolicy, origin: PolicyOrigin}]
	if pl != nil && pl.Policy != nil {
		for _, e := range pl.Policy.Entries {
			if strings.EqualFold(e.NodeID, origin) {
				continue
			}
			_, en, err := net.ParseCIDR(e.Subnet)
			if err != nil || !cidrOverlap(n, en) {
				continue
			}
			return fmt.Errorf("subnet %s 与节点 %s 的授权 subnet %s 重叠", subnet, e.NodeID, e.Subnet)
		}
	}
	for key, l := range t.lsaTable {
		typ := key.typ
		if typ == 0 {
			typ = LSATypeTopology
		}
		if typ != LSATypeTopology || l == nil || l.Subnet == "" || strings.EqualFold(l.Origin, origin) {
			continue
		}
		_, on, err := net.ParseCIDR(l.Subnet)
		if err != nil || !cidrOverlap(n, on) {
			continue
		}
		return fmt.Errorf("subnet %s 与节点 %s 的 subnet %s 重叠", subnet, l.Origin, l.Subnet)
	}
	return nil
}

// SetPolicyRequired toggles fail-closed policy enforcement.
func (t *Topology) SetPolicyRequired(required bool) {
	t.mu.Lock()
	t.policyRequired = required
	t.mu.Unlock()
}

// PolicyRequired reports whether policy enforcement is fail-closed.
func (t *Topology) PolicyRequired() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.policyRequired
}

// policyWarnOnce logs once per (origin, kind) so a persistently unauthorized
// advertisement does not flood the 15s refresh cycle.
func (t *Topology) policyWarnOnce(origin, kind, format string, args ...interface{}) {
	key := origin + "|" + kind
	t.mu.Lock()
	if t.policyWarned[key] {
		t.mu.Unlock()
		return
	}
	t.policyWarned[key] = true
	t.mu.Unlock()
	util.LogModuleWarn("mesh", format, args...)
}

// ReconcileLSAsWithPolicy 在策略更新或切换到 required 后清理不再被授权的
// 拓扑 LSA（subnet 不符；required 下无条目）。prefix/domain 的裁剪由路由
// 计算期完成，这里只处理“整条 LSA 不应再被信任”的情况。
func (t *Topology) ReconcileLSAsWithPolicy() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	changed := false
	for key, l := range t.lsaTable {
		typ := key.typ
		if typ == 0 {
			typ = LSATypeTopology
		}
		if typ != LSATypeTopology || l == nil {
			continue
		}
		if err := t.checkPolicyLocked(l.Origin, l.Subnet); err != nil {
			if l.Version > t.lsaFloor[key] {
				t.lsaFloor[key] = l.Version
			}
			delete(t.lsaTable, key)
			changed = true
		}
	}
	return changed
}

// checkPolicyLocked 是入库期的硬校验：策略文档在场时，节点必须有授权条目
// （required），且声明的 subnet 必须与授权精确一致。prefix/domain 的逐条
// 过滤发生在路由计算期——保持 LSA 原样，避免破坏 v3 的 wire/blob 相等约束。
func (t *Topology) checkPolicyLocked(nodeID, subnet string) error {
	pl := t.lsaTable[lsaKey{typ: LSATypePolicy, origin: PolicyOrigin}]
	if pl == nil || pl.Policy == nil {
		if t.policyRequired {
			return fmt.Errorf("策略缺失（policy-mode=required），拒绝 %s 的拓扑 LSA", nodeID)
		}
		return nil
	}
	entry := pl.Policy.EntryFor(nodeID)
	if entry == nil {
		if t.policyRequired {
			return fmt.Errorf("节点 %s 不在授权策略（epoch %d）", nodeID, pl.Policy.Epoch)
		}
		// optional：保留拓扑可见性，但路由计算期不会放行任何 prefix/domain。
		return nil
	}
	if !entry.AllowsSubnet(subnet) {
		return fmt.Errorf("节点 %s 宣告 subnet %q 与授权 %q 不符（policy epoch %d）",
			nodeID, subnet, entry.Subnet, pl.Policy.Epoch)
	}
	return nil
}

// HasCapability reports whether the origin advertised cap in its topology LSA.
func (t *Topology) HasCapability(nodeID, cap string) bool {
	if nodeID == "" || cap == "" {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	l := t.lsaTable[lsaKey{typ: LSATypeTopology, origin: nodeID}]
	if l == nil {
		return false
	}
	for _, c := range l.Caps {
		if c == cap {
			return true
		}
	}
	return false
}

// normalizeCaps bounds and canonicalizes capability hints from the wire.
// Capabilities are unsigned hints used only for transport-format selection, so
// this is about resource bounds and determinism, not trust.
func normalizeCaps(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, c := range in {
		c = strings.TrimSpace(c)
		if c == "" || len(c) > 64 || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
		if len(out) >= 16 {
			break
		}
	}
	sort.Strings(out)
	return out
}

// SubnetForNode returns the subnet an origin advertised, or nil when unknown.
// The LSDB is the sole authority for node → subnet; the returned pointer is the
// immutable cached form and must not be mutated by callers.
func (t *Topology) SubnetForNode(nodeID string) *net.IPNet {
	if nodeID == "" {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	l := t.lsaTable[lsaKey{typ: LSATypeTopology, origin: nodeID}]
	if l == nil {
		return nil
	}
	return l.subnetNet
}

// upsertLSALocked stores adv only when its version is strictly newer than the
// one already known and above the origin's prune floor. Callers hold t.mu.
func (t *Topology) upsertLSALocked(adv *NodeLSA) (accepted, contentChanged bool) {
	if adv.Origin == "" {
		return false, false
	}
	key := lsaKeyOf(adv)
	if floor, ok := t.lsaFloor[key]; ok && adv.Version <= floor {
		return false, false
	}
	cur, ok := t.lsaTable[key]
	if ok && adv.Version <= cur.Version {
		// 仅更高版本可入（gossip v2 G1 语义保持）：版本不变的重发是中继/兜底
		// 副本，绝不刷新 LastSeen——这是"消失 origin 不可被中继复活"的反重写
		// 不变量。保活由 origin 周期性重 originate（版本 bump）实现。
		return false, false
	}
	changed := !ok || !lsaContentEqual(cur, adv)
	adv.LastSeen = time.Now()
	if adv.Subnet != "" {
		if _, n, err := net.ParseCIDR(adv.Subnet); err == nil {
			adv.subnetNet = n
		}
	}
	t.lsaRev++
	adv.rev = t.lsaRev
	t.lsaTable[key] = adv
	if adv.Type == LSATypeRoster && adv.Roster != nil && db.IsInitialized() {
		if raw, err := json.Marshal(adv.Roster); err == nil {
			_ = db.PutMeshRoster(raw)
		}
	}
	if adv.Type == LSATypePolicy && adv.Policy != nil && db.IsInitialized() {
		if raw, err := json.Marshal(adv.Policy); err == nil {
			_ = db.PutMeshPolicy(raw)
		}
	}
	return true, changed
}

// ChangedSince returns the LSAs that entered or changed after the given
// watermark, plus the current watermark. It is the delta source for
// incremental flooding (gossip Phase 1): a caller that tracks the last
// watermark it broadcast sends exactly these entries and then stores the
// returned rev. Pruned entries are intentionally absent — receivers age them
// out by TTL, so there is no withdraw frame.
func (t *Topology) ChangedSince(since uint64) ([]*NodeLSA, uint64) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]*NodeLSA, 0)
	for _, l := range t.lsaTable {
		if l.rev > since {
			out = append(out, l)
		}
	}
	return out, t.lsaRev
}

// lsaContentEqual compares the routable content of two advertisements,
// ignoring version and link quality: quality changes every ping cycle and must
// not trigger a re-flood.
func lsaContentEqual(a, b *NodeLSA) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Subnet != b.Subnet {
		return false
	}
	if !stringSetEqual(a.Caps, b.Caps) {
		return false
	}
	if !stringSetEqual(a.Routes, b.Routes) || !stringSetEqual(a.Domains, b.Domains) {
		return false
	}
	if len(a.Neighbors) != len(b.Neighbors) {
		return false
	}
	for i := range a.Neighbors {
		if !compareGossipNeighbors(a.Neighbors[i], b.Neighbors[i]) {
			return false
		}
	}
	if a.Type == LSATypePolicy || b.Type == LSATypePolicy {
		aj, _ := json.Marshal(a.Policy)
		bj, _ := json.Marshal(b.Policy)
		return bytes.Equal(aj, bj)
	}
	return true
}

// claimContentEqual 比较两份线上 LSA 的可路由内容（复用 lsaContentEqual 语义，
// 忽略版本与链路质量），供内容驱动版本判定使用。
func claimContentEqual(a, b *GossipClaimedSubnet) bool {
	if a == nil || b == nil {
		return a == b
	}
	return lsaContentEqual(
		&NodeLSA{Subnet: a.Subnet, Caps: a.Caps, Routes: a.Routes, Domains: a.Domains, Neighbors: a.Neighbors},
		&NodeLSA{Subnet: b.Subnet, Caps: b.Caps, Routes: b.Routes, Domains: b.Domains, Neighbors: b.Neighbors},
	)
}

// stringSetEqual compares two string slices as multisets, independent of order.
func stringSetEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, s := range a {
		counts[s]++
	}
	for _, s := range b {
		counts[s]--
		if counts[s] < 0 {
			return false
		}
	}
	return true
}

// pruneStaleLSAs drops advertisements not refreshed within maxAge and records
// their version as a floor so they cannot be resurrected. Returns true if the
// table changed. Non-aging types（如名单）跳过：见 lsaAges。
func (t *Topology) pruneStaleLSAs(maxAge time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	cutoff := time.Now().Add(-maxAge)
	changed := false
	for key, l := range t.lsaTable {
		if !lsaAges(key.typ) {
			continue
		}
		if l.LastSeen.Before(cutoff) {
			if l.Version > t.lsaFloor[key] {
				t.lsaFloor[key] = l.Version
			}
			delete(t.lsaTable, key)
			changed = true
		}
	}
	return changed
}

// LSADigest 是 LSDB 摘要的一个条目：每条 gossip 携带全部已知 (type,origin)
// 的最高版本，形成版本向量对账（设计 §7 邻接三段式：DBD 摘要 + 按需增量）。
type LSADigest struct {
	Type    uint8  `json:"t"`
	Origin  string `json:"o"`
	Version uint64 `json:"v"`
}

// Digests 返回本节点 LSDB 全部 LSA 的版本向量（含名单等所有类型）。
// 自身 origin 的拓扑版本由 broadcastGossip 用 ownLSA.Version 补充。
func (t *Topology) Digests() []LSADigest {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]LSADigest, 0, len(t.lsaTable))
	for key, l := range t.lsaTable {
		out = append(out, LSADigest{Type: key.typ, Origin: key.origin, Version: l.Version})
	}
	return out
}

// SyncDiff 把对端摘要与本端 LSDB 对比（双向增量）：
//   - push：本端更新或对端缺失的 LSA → 由调用方单播推给对端；
//   - want：对端更新或本端缺失的 → 由调用方按 FrameGossipPull 拉取。
//
// 对端摘要中 origin == selfID 的条目忽略：自己的拓扑 LSA 永远权威（永不接受
// 回声覆盖），而名单的 origin 是固定信任锚，不可能是 selfID。
func (t *Topology) SyncDiff(digests []LSADigest, selfID string) (push []*NodeLSA, want []LSADigest) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	peerHas := make(map[lsaKey]uint64, len(digests))
	for _, d := range digests {
		ty := d.Type
		if ty == 0 {
			ty = LSATypeTopology
		}
		peerHas[lsaKey{typ: ty, origin: d.Origin}] = d.Version
		if d.Origin == selfID {
			continue // 自身权威，见上
		}
		if cur, ok := t.lsaTable[lsaKey{typ: ty, origin: d.Origin}]; !ok || d.Version > cur.Version {
			want = append(want, LSADigest{Type: ty, Origin: d.Origin, Version: d.Version})
		}
	}
	for key, l := range t.lsaTable {
		if key.origin == selfID {
			continue // 自己的 LSA 由 ownLSA 周期宣告，不需要 push
		}
		if v, ok := peerHas[key]; !ok || l.Version > v {
			push = append(push, l)
		}
	}
	return push, want
}

// linkIdentity identifies one physical link to a node. An outbound link is
// identified by its configured proxy name; only links without a proxy name
// fall back to the seq pair. Two entries with the same nodeID but different
// identities are distinct links (a node may reach us through several proxies)
// and must both stay registered.
func linkIdentity(s PeerSender) string {
	if s == nil {
		return ""
	}
	if name := s.GetProxyName(); name != "" {
		return "proxy:" + name
	}
	return fmt.Sprintf("seq:%d/%d", s.GetLocalSeq(), s.GetRemoteSeq())
}

// RegisterPeer creates a new PeerInfo entry for a connected peer.
func (t *Topology) RegisterPeer(sender PeerSender) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Drop the stale entry of the *same link* (reconnect before the old entry
	// was unregistered). Matching on nodeID alone would delete a second, live
	// link to the same node and collapse its topology edge to a single link.
	if id := sender.GetNodeID(); id != "" {
		self := linkIdentity(sender)
		kept := t.peers[:0]
		for _, p := range t.peers {
			if p.Sender != sender && p.NodeID() == id && linkIdentity(p.Sender) == self {
				continue
			}
			kept = append(kept, p)
		}
		t.peers = kept
	}
	t.peers = append(t.peers, &PeerInfo{
		Sender:   sender,
		LastSeen: time.Now(),
	})
}

// UnregisterPeer removes a peer entry by Sender pointer.
func (t *Topology) UnregisterPeer(sender PeerSender) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, p := range t.peers {
		if p.Sender == sender {
			t.peers = append(t.peers[:i], t.peers[i+1:]...)
			return
		}
	}
}

// UpdateGossip folds a peer's flooded LSAs into the link-state database and
// refreshes the peer's raw view for the admin pages.
//
// accepted is true when at least one advertisement carried a newer version
// (stored and LastSeen refreshed); contentChanged is true when that version
// actually changed routable content. Only the origin's own issuance can be
// newer, so a relayed copy never extends another node's lifetime — the
// property that makes a partitioned origin age out instead of circulating.
func (t *Topology) UpdateGossip(sender PeerSender, info GossipInfo) (accepted, contentChanged bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	var peer *PeerInfo
	idx := -1
	for i, p := range t.peers {
		if p.Sender == sender {
			peer = p
			idx = i
			break
		}
	}
	if peer == nil {
		return false, false
	}

	senderID := sender.GetNodeID()

	// 证书自举（设计 §7）：发送方随 gossip 分发自己的节点证书，验链+CN+名单
	// 核对通过后入缓存，供本帧及后续 LSA 验签使用。持写锁，用锁内变体。
	if len(info.Cert) > 0 {
		if err := t.setPeerCertLocked(senderID, info.Cert); err != nil {
			util.LogModuleWarn("mesh", "peer cert from %s rejected: %v", senderID, err)
		}
	}
	// 证书束消费（G3 修订）：多跳分发来的 origin 证书逐个验证入库
	// （CA 链 + CN/名单核对），失败条目告警跳过，不阻断其余——入库后本帧
	// 及后续来自这些 origin 的签名 LSA 才可验签。
	for _, der := range info.Certs {
		if err := t.setPeerCertFromDER(der); err != nil {
			util.LogModuleWarn("mesh", "cert bundle entry rejected: %v", err)
		}
	}

	// Legacy flat routes/domains are folded into the matching origin's LSA so
	// a node that still sends the flat form keeps working. A per-LSA copy
	// always wins when present.
	routesByOrigin := make(map[string][]string)
	for _, r := range info.Routes {
		if r.NodeID == "" || r.Prefix == "" {
			continue
		}
		routesByOrigin[r.NodeID] = append(routesByOrigin[r.NodeID], r.Prefix)
	}
	domainsByOrigin := make(map[string][]string)
	for _, ds := range info.DomainSuffixes {
		if ds.NodeID == "" || ds.Suffix == "" {
			continue
		}
		domainsByOrigin[ds.NodeID] = append(domainsByOrigin[ds.NodeID], ds.Suffix)
	}

	for _, cs := range info.ClaimedSubnets {
		if cs.NodeID == "" {
			continue
		}
		routes := cs.Routes
		if len(routes) == 0 {
			routes = routesByOrigin[cs.NodeID]
		}
		domains := cs.Domains
		if len(domains) == 0 {
			domains = domainsByOrigin[cs.NodeID]
		}
		// Our own LSA is authoritative and rebuilt on demand; an echoed copy
		// must never shadow it.
		if cs.NodeID == t.selfID {
			continue
		}
		// v56 起只接受 v3 签名父字段；v1/v2 兼容回退已移除。
		verifiedV3 := false
		var v3Body *signedTopologyV3
		originCert := t.certTable[cs.NodeID]
		if originCert != nil {
			now := time.Now()
			if now.Before(originCert.NotBefore) || now.After(originCert.NotAfter) {
				delete(t.certTable, cs.NodeID)
				if db.IsInitialized() {
					_ = db.DeleteNodeCertCache(cs.NodeID)
				}
				originCert = nil
			}
		}
		if originCert != nil && identity.Current() != nil &&
			(len(cs.SigV3) > 0 || len(cs.SignedV3) > 0 ||
				len(cs.SigV4) > 0 || len(cs.SignedV4) > 0) {
			body, err := VerifyTopologyLSA(&cs, originCert)
			if err != nil {
				util.LogModuleWarn("mesh", "LSA from %s rejected: %v", cs.NodeID, err)
				continue
			}
			verifiedV3 = true
			v3Body = body
		}
		if t.identityRequired && !verifiedV3 {
			util.LogModuleWarn("mesh", "LSA from %s rejected: 缺少有效 v3 origin 签名（required 模式）", cs.NodeID)
			continue
		}
		bothCapable := sender.SupportsIdentity() && identity.Current() != nil
		if !verifiedV3 && !t.unverifiedWarned[cs.NodeID] {
			if bothCapable {
				util.LogModuleWarn("mesh", "LSA from %s accepted UNVERIFIED（optional；v3 签名缺失）", cs.NodeID)
			} else {
				util.LogModuleWarn("mesh", "LSA from %s accepted UNVERIFIED（optional 混跑期）", cs.NodeID)
			}
			t.unverifiedWarned[cs.NodeID] = true
		}
		// v3 uses the signed parent blob as the authoritative content.
		if v3Body != nil {
			cs.Subnet = v3Body.Subnet
			cs.Version = v3Body.Version
			cs.Neighbors = v3Body.Neighbors
			routes = append([]string(nil), v3Body.Routes...)
			domains = append([]string(nil), v3Body.Domains...)
		}
		// 授权面硬校验：策略在场时 subnet 必须精确匹配；required 下无条目直接
		// 拒绝。prefix/domain 的逐条过滤在 recomputeRoutes 做（保持 LSA 原样）。
		if err := t.checkPolicyLocked(cs.NodeID, cs.Subnet); err != nil {
			key := cs.NodeID + "|lsa"
			if !t.policyWarned[key] {
				t.policyWarned[key] = true
				util.LogModuleWarn("mesh", "LSA from %s rejected by policy: %v", cs.NodeID, err)
			}
			continue
		}
		if err := t.checkSubnetOverlapLocked(cs.NodeID, cs.Subnet); err != nil {
			key := cs.NodeID + "|subnet-overlap"
			if !t.policyWarned[key] {
				t.policyWarned[key] = true
				util.LogModuleWarn("mesh", "LSA from %s rejected: %v", cs.NodeID, err)
			}
			continue
		}
		adv := &NodeLSA{
			Type:       LSATypeTopology,
			Origin:     cs.NodeID,
			Version:    cs.Version,
			Subnet:     cs.Subnet,
			Neighbors:  cs.Neighbors,
			Routes:     routes,
			Domains:    domains,
			Caps:       normalizeCaps(cs.Caps),
			SignedV3:   cs.SignedV3,
			SigV3:      cs.SigV3,
			SignedV4:   cs.SignedV4,
			SigV4:      cs.SigV4,
			V3Verified: verifiedV3 && len(cs.SigV3) > 0,
			V4Verified: verifiedV3 && len(cs.SigV4) > 0,
			Unverified: !verifiedV3,
			via:        senderID,
		}
		ok, changed := t.upsertLSALocked(adv)
		accepted = accepted || ok
		contentChanged = contentChanged || changed
	}

	// Gossip claim tracing (mesh=debug): shows exactly what a peer told us.
	// This is wire-level diagnosis only — the peer's address view is derived
	// from the LSDB above, never from an individual frame.
	if util.GetModuleLogLevel("mesh") <= util.LogLevelDebug {
		util.LogModuleDebug("mesh", "[GOSSIP-IN] from=%s claims=%s",
			senderID, summarizeGossipClaims(info.ClaimedSubnets))
	}

	// Adjacency state is refreshed here; LSA content is not copied into
	// PeerInfo (see the type comment). Replace the pointer rather than mutating
	// in place: readers hold *PeerInfo without t.mu.
	t.peers[idx] = &PeerInfo{Sender: peer.Sender, LastSeen: time.Now()}

	return accepted, contentChanged
}

// GetAllPeers returns a snapshot of all peers.
func (t *Topology) GetAllPeers() []*PeerInfo {
	t.mu.RLock()
	defer t.mu.RUnlock()

	result := make([]*PeerInfo, len(t.peers))
	copy(result, t.peers)
	return result
}

// GetPeer returns a peer by nodeID, or nil if not found.
func (t *Topology) GetPeer(nodeID string) *PeerInfo {
	t.mu.RLock()
	defer t.mu.RUnlock()

	for _, peer := range t.peers {
		if peer.NodeID() == nodeID {
			return peer
		}
	}
	return nil
}

// DeriveVIPFromSubnet computes the .1 VIP address from a subnet.
func DeriveVIPFromSubnet(subnet *net.IPNet) net.IP {
	if subnet == nil {
		return nil
	}
	baseIP := subnet.IP.To4()
	if baseIP == nil {
		return nil
	}
	vip := make(net.IP, 4)
	copy(vip, baseIP)
	vip[3] |= 1
	return vip
}

// DeriveGIPFromSubnet computes the .3 GIP address from a subnet.
func DeriveGIPFromSubnet(subnet *net.IPNet) net.IP {
	if subnet == nil {
		return nil
	}
	baseIP := subnet.IP.To4()
	if baseIP == nil {
		return nil
	}
	gip := make(net.IP, 4)
	copy(gip, baseIP)
	gip[3] |= 3
	return gip
}

// compareGossipNeighbors compares two GossipNeighbor structs for equality.
// Only link identity fields participate: SRTT/LossRate/Jitter change every
// ping cycle and must NOT mark gossip as changed (that would recompute routes
// every cycle); quality updates flow through the periodic recompute instead.
func compareGossipNeighbors(a, b GossipNeighbor) bool {
	if a.NodeID != b.NodeID {
		return false
	}
	if len(a.Links) != len(b.Links) {
		return false
	}
	// Simple comparison - order matters
	for i := range a.Links {
		if a.Links[i].LocalSeq != b.Links[i].LocalSeq ||
			a.Links[i].RemoteSeq != b.Links[i].RemoteSeq ||
			a.Links[i].FriendlyName != b.Links[i].FriendlyName ||
			a.Links[i].Cost != b.Links[i].Cost ||
			a.Links[i].LegMTU != b.Links[i].LegMTU ||
			a.Links[i].CapacityBps != b.Links[i].CapacityBps {
			return false
		}
	}
	return true
}
