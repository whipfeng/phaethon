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

// PeerRouteEntry represents a route learned from a peer, referencing the owner node.
type PeerRouteEntry struct {
	Prefix    *net.IPNet
	PrefixStr string
	NodeID    string // route owner
}

// PeerDomainSuffixEntry represents a domain suffix learned from a peer, referencing the owner node.
type PeerDomainSuffixEntry struct {
	Suffix string
	NodeID string // domain suffix owner
}

// PeerClaimedSubnetEntry represents one link-state advertisement as last seen
// from a peer, kept for the admin per-peer view. Hop is only the handshake
// marker carried on the wire (0 = sender's own LSA, 1 = relayed); it is NOT a
// distance and is never used for routing.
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

// summarizePeerClaims renders inbound claims for logging.
func summarizePeerClaims(claims []PeerClaimedSubnetEntry) string {
	if len(claims) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(claims))
	for _, c := range claims {
		parts = append(parts, fmt.Sprintf("%s@%s(v%d){%s}",
			c.NodeID, c.SubnetStr, c.Version, summarizeNeighbors(c.Neighbors)))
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

// PeerInfo holds the information received from a peer via gossip.
// Created by RegisterPeer, destroyed by UnregisterPeer.
// Data follows the connection lifecycle.
type PeerInfo struct {
	Sender         PeerSender
	Subnet         *net.IPNet
	SubnetStr      string
	DomainSuffixes []PeerDomainSuffixEntry
	Routes         []PeerRouteEntry
	ClaimedSubnets []PeerClaimedSubnetEntry
	LastSeen       time.Time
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
	// Sig 是 origin 对本 LSA 的签名（设计 §7）；旧节点不产出，接收方按
	// 能力协商处理（optional 接受+标记，required 拒绝）。
	Sig []byte `json:"sig,omitempty"`
	// SigV2 覆盖全部选路内容（含 Cost/MTU）；旧节点忽略此字段。
	SigV2 []byte `json:"sigV2,omitempty"`
	// SignedV3 是 v3 签名父字段（规范化 JSON blob），SigV3 覆盖它；旧节点
	// 忽略两者并回退 SigV2。转发者必须原样保留 SignedV3。
	SignedV3 json.RawMessage `json:"signedV3,omitempty"`
	SigV3    []byte          `json:"sigV3,omitempty"`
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

	// Roster 是 type=LSATypeRoster 的负载：CA 签发的 nodeID→指纹名单。
	Roster *RosterLSA
	// Policy 是 type=LSATypePolicy 的负载：CA/授权方签发的 nodeID→可宣告集合。
	Policy *PolicyLSA

	// Sig 是 type=LSATypeTopology 的原始作者签名（设计 §7）：origin 节点私钥
	// 对 CanonicalTopologyLSA 的 ECDSA 签名；转发者原样搬运。
	Sig []byte
	// SigV2 是覆盖全部选路内容的新格式签名；旧节点忽略，新 relay 原样保留。
	SigV2 []byte
	// SignedV3/SigV3 是 v3 签名父字段及其签名；V3Verified 表示本副本已通过
	// v3 端到端验签。relay 原样保留两者（旧 relay 会丢弃，回退 v2）。
	SignedV3   json.RawMessage
	SigV3      []byte
	V3Verified bool
	// V2Verified 表示本副本已通过 origin 的 v2 端到端验签。
	V2Verified bool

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
	caCert, err := identity.CACertFromPEM(id.CACertPEM)
	if err != nil {
		return
	}
	var best *RosterLSA
	if db.IsInitialized() {
		if raw, err := db.GetMeshRoster(); err == nil && len(raw) > 0 {
			var r RosterLSA
			if json.Unmarshal(raw, &r) == nil && r.Epoch > 0 &&
				identity.VerifyRoster(&r, caCert) == nil && len(r.Entries) > 0 {
				best = &r
			}
		}
	}
	if id.Dir != "" {
		if r, err := identity.LoadRosterFile(id.Dir, caCert); err == nil {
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
	t.lsaTable[lsaKey{typ: LSATypeRoster, origin: RosterOrigin}] = &NodeLSA{
		Type: LSATypeRoster, Origin: RosterOrigin, Version: best.Epoch, Roster: best,
	}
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
	caCert, err := identity.CACertFromPEM(id.CACertPEM)
	if err != nil {
		return
	}
	best := loadBestPolicy(id, caCert)
	if best == nil {
		return
	}
	t.lsaTable[lsaKey{typ: LSATypePolicy, origin: PolicyOrigin}] = &NodeLSA{
		Type: LSATypePolicy, Origin: PolicyOrigin, Version: best.Epoch, Policy: best,
	}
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
	// 名单在场 → nodeID 必须在名单且指纹一致（换证 = 名单先行更新）。
	if rosterLSA != nil && rosterLSA.Roster != nil && len(rosterLSA.Roster.Entries) > 0 {
		found := false
		for _, e := range rosterLSA.Roster.Entries {
			if strings.EqualFold(e.NodeID, nodeID) {
				if !strings.EqualFold(e.Fingerprint, fp) {
					return fmt.Errorf("cert fingerprint mismatch for %s（名单 epoch %d）: 证书 %s ≠ 名单 %s",
						nodeID, rosterLSA.Roster.Epoch, fp, e.Fingerprint)
				}
				found = true
				break
			}
		}
		if !found {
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
		if typ != LSATypeTopology || l.Origin != origin || l.V2Verified || l.V3Verified {
			continue
		}
		if len(l.SigV3) > 0 && len(l.SignedV3) > 0 {
			claim := GossipClaimedSubnet{
				NodeID: l.Origin, Version: l.Version, Subnet: l.Subnet,
				Neighbors: l.Neighbors, Routes: l.Routes, Domains: l.Domains,
				SignedV3: l.SignedV3, SigV3: l.SigV3,
			}
			if _, err := VerifyTopologyLSAV3(&claim, cert); err == nil {
				l.V3Verified = true
				l.Unverified = false
				continue
			}
		}
		if len(l.SigV2) > 0 {
			claim := GossipClaimedSubnet{
				NodeID: l.Origin, Version: l.Version, Subnet: l.Subnet,
				Neighbors: l.Neighbors, Routes: l.Routes, Domains: l.Domains, SigV2: l.SigV2,
			}
			if err := VerifyTopologyLSAV2(&claim, cert); err == nil {
				l.V2Verified = true
				l.Unverified = false
				continue
			}
			if l.Version > t.lsaFloor[key] {
				t.lsaFloor[key] = l.Version
			}
			delete(t.lsaTable, key)
			continue
		}
		if len(l.Sig) > 0 {
			claim := GossipClaimedSubnet{
				NodeID: l.Origin, Version: l.Version, Subnet: l.Subnet,
				Neighbors: l.Neighbors, Routes: l.Routes, Domains: l.Domains, Sig: l.Sig,
			}
			if err := VerifyTopologyLSA(&claim, cert); err == nil {
				l.Unverified = false
			}
		}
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
		if strings.EqualFold(e.NodeID, nodeID) {
			return strings.EqualFold(e.Fingerprint, fingerprint)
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
	allowed := make(map[string]string, len(rosterLSA.Roster.Entries))
	for _, e := range rosterLSA.Roster.Entries {
		allowed[strings.ToLower(e.NodeID)] = strings.ToLower(e.Fingerprint)
	}
	changed := false
	for nodeID, cert := range t.certTable {
		fp := certFingerprint(cert.Raw)
		if want, ok := allowed[strings.ToLower(nodeID)]; ok && want == strings.ToLower(fp) {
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
			if typ != LSATypeTopology || l.V2Verified || l.V3Verified {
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
// v3 is the signed-parent verified count; v2Only is v2-verified but not v3;
// v1Only is v1-verified; unverified is neither. v3Percent is the go/no-go
// signal for requiring v3 and removing v2.
func (t *Topology) SignatureCoverage() map[string]interface{} {
	t.mu.RLock()
	defer t.mu.RUnlock()
	v3, v2Only, v1Only, unverified := 0, 0, 0, 0
	for key, l := range t.lsaTable {
		typ := key.typ
		if typ == 0 {
			typ = LSATypeTopology
		}
		if typ != LSATypeTopology || l == nil {
			continue
		}
		switch {
		case l.V3Verified:
			v3++
		case l.V2Verified:
			v2Only++
		case !l.Unverified:
			v1Only++
		default:
			unverified++
		}
	}
	total := v3 + v2Only + v1Only + unverified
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

// SubnetForNode returns the subnet an origin advertised, or nil when unknown.
func (t *Topology) SubnetForNode(nodeID string) *net.IPNet {
	if nodeID == "" {
		return nil
	}
	t.mu.RLock()
	l := t.lsaTable[lsaKey{typ: LSATypeTopology, origin: nodeID}]
	t.mu.RUnlock()
	if l == nil || l.Subnet == "" {
		return nil
	}
	_, ipNet, err := net.ParseCIDR(l.Subnet)
	if err != nil {
		return nil
	}
	return ipNet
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
		&NodeLSA{Subnet: a.Subnet, Routes: a.Routes, Domains: a.Domains, Neighbors: a.Neighbors},
		&NodeLSA{Subnet: b.Subnet, Routes: b.Routes, Domains: b.Domains, Neighbors: b.Neighbors},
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

	var subnet *net.IPNet
	var subnetStr string
	var displayClaims []PeerClaimedSubnetEntry
	for _, cs := range info.ClaimedSubnets {
		if cs.NodeID == "" {
			continue
		}
		var ipNet *net.IPNet
		if cs.Subnet != "" {
			if _, parsed, err := net.ParseCIDR(cs.Subnet); err == nil {
				ipNet = parsed
			}
		}
		routes := cs.Routes
		if len(routes) == 0 {
			routes = routesByOrigin[cs.NodeID]
		}
		domains := cs.Domains
		if len(domains) == 0 {
			domains = domainsByOrigin[cs.NodeID]
		}
		if ipNet != nil {
			displayClaims = append(displayClaims, PeerClaimedSubnetEntry{
				Subnet:    ipNet,
				SubnetStr: ipNet.String(),
				NodeID:    cs.NodeID,
				Version:   cs.Version,
				Hop:       cs.Hop,
				Neighbors: cs.Neighbors,
			})
		}
		// Our own LSA is authoritative and rebuilt on demand; an echoed copy
		// must never shadow it.
		if cs.NodeID == t.selfID {
			continue
		}
		// 双签名迁移：v1 保持旧节点兼容；v2 覆盖 Cost/MTU 等全部选路内容。
		// optional 接受旧格式并标记；required 只接受通过 origin v2 验签的 LSA。
		verifiedV1, verifiedV2, verifiedV3 := false, false, false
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
		if originCert != nil && identity.Current() != nil {
			check := func(tag string, sig []byte, verify func() error) (bool, error) {
				key := fmt.Sprintf("%s|%s|%d|%x|%x", tag, cs.NodeID, cs.Version, sha256.Sum256(originCert.Raw), sha256.Sum256(sig))
				if okRes, cached := t.sigCache[key]; cached {
					if !okRes {
						return false, fmt.Errorf("cached invalid %s signature", tag)
					}
					return true, nil
				}
				if err := verify(); err != nil {
					if len(t.sigCache) > 4096 {
						t.sigCache = make(map[string]bool)
					}
					t.sigCache[key] = false
					return false, err
				}
				if len(t.sigCache) > 4096 {
					t.sigCache = make(map[string]bool)
				}
				t.sigCache[key] = true
				return true, nil
			}
			if len(cs.SigV3) > 0 {
				body, err := VerifyTopologyLSAV3(&cs, originCert)
				if err == nil {
					verifiedV3 = true
					v3Body = body
				} else {
					util.LogModuleWarn("mesh", "LSA from %s v3 验签失败，回退 v2: %v", cs.NodeID, err)
				}
			}
			if !verifiedV3 {
				if len(cs.Sig) > 0 {
					ok, err := check("v1", cs.Sig, func() error { return VerifyTopologyLSA(&cs, originCert) })
					if err != nil {
						util.LogModuleWarn("mesh", "LSA from %s rejected: %v", cs.NodeID, err)
						continue
					}
					verifiedV1 = ok
				}
				if len(cs.SigV2) > 0 {
					ok, err := check("v2", cs.SigV2, func() error { return VerifyTopologyLSAV2(&cs, originCert) })
					if err != nil {
						util.LogModuleWarn("mesh", "LSA from %s rejected: %v", cs.NodeID, err)
						continue
					}
					verifiedV2 = ok
				}
			}
		}
		verified := verifiedV1 || verifiedV2 || verifiedV3
		if t.identityRequired && !verifiedV2 && !verifiedV3 {
			util.LogModuleWarn("mesh", "LSA from %s rejected: 缺少有效 v2/v3 origin 签名（required 模式）", cs.NodeID)
			continue
		}
		bothCapable := sender.SupportsIdentity() && identity.Current() != nil
		if !verified && !t.unverifiedWarned[cs.NodeID] {
			if bothCapable {
				util.LogModuleWarn("mesh", "LSA from %s accepted UNVERIFIED（bothCapable 混跑期；required 待 v2 全覆盖）", cs.NodeID)
			} else {
				util.LogModuleWarn("mesh", "LSA from %s accepted UNVERIFIED（optional 混跑期）", cs.NodeID)
			}
			t.unverifiedWarned[cs.NodeID] = true
		}
		// v3 uses the signed parent blob as the authoritative content; v2/v1 use
		// the wire fields (v2 covers them). VerifyTopologyLSAV3 already checked
		// that the wire fields match the blob.
		if v3Body != nil {
			cs.Subnet = v3Body.Subnet
			cs.Version = v3Body.Version
			cs.Neighbors = v3Body.Neighbors
			routes = append([]string(nil), v3Body.Routes...)
			domains = append([]string(nil), v3Body.Domains...)
		} else if verified {
			routes = append([]string(nil), cs.Routes...)
			domains = append([]string(nil), cs.Domains...)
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
			Sig:        cs.Sig,
			SigV2:      cs.SigV2,
			SignedV3:   cs.SignedV3,
			SigV3:      cs.SigV3,
			V2Verified: verifiedV2,
			V3Verified: verifiedV3,
			Unverified: !verified,
			via:        senderID,
		}
		ok, changed := t.upsertLSALocked(adv)
		accepted = accepted || ok
		contentChanged = contentChanged || changed
		// The sender's own advertisement (Hop==0) names the subnet backing its
		// LinkNIC; P2P already validated it during handshake.
		if cs.Hop == 0 && cs.NodeID == senderID && ipNet != nil {
			subnet = ipNet
			subnetStr = ipNet.String()
		}
	}

	// Raw per-peer view for admin/legacy readers (routing reads the LSA table).
	var routes []PeerRouteEntry
	seenRoute := make(map[string]bool)
	addRoute := func(prefix, nodeID string) {
		_, ipNet, err := net.ParseCIDR(prefix)
		if err != nil {
			return
		}
		canon := ipNet.String()
		key := nodeID + "|" + canon
		if seenRoute[key] {
			return
		}
		seenRoute[key] = true
		routes = append(routes, PeerRouteEntry{Prefix: ipNet, PrefixStr: canon, NodeID: nodeID})
	}
	for _, r := range info.Routes {
		addRoute(r.Prefix, r.NodeID)
	}
	for _, cs := range info.ClaimedSubnets {
		for _, r := range cs.Routes {
			addRoute(r, cs.NodeID)
		}
	}
	seenDomain := make(map[string]bool)
	var domainSuffixes []PeerDomainSuffixEntry
	addDomain := func(suffix, nodeID string) {
		key := nodeID + "|" + suffix
		if suffix == "" || seenDomain[key] {
			return
		}
		seenDomain[key] = true
		domainSuffixes = append(domainSuffixes, PeerDomainSuffixEntry{Suffix: suffix, NodeID: nodeID})
	}
	for _, ds := range info.DomainSuffixes {
		addDomain(ds.Suffix, ds.NodeID)
	}
	for _, cs := range info.ClaimedSubnets {
		for _, d := range cs.Domains {
			addDomain(d, cs.NodeID)
		}
	}

	// Gossip claim tracing (mesh=debug): shows exactly what a peer told us.
	if util.GetModuleLogLevel("mesh") <= util.LogLevelDebug {
		util.LogModuleDebug("mesh", "[GOSSIP-IN] from=%s claims=%s",
			senderID, summarizePeerClaims(displayClaims))
	}

	// Publish a NEW PeerInfo instead of mutating the existing one in place:
	// readers hold *PeerInfo pointers and read fields without t.mu, so a
	// replaced pointer keeps every read internally consistent.
	t.peers[idx] = &PeerInfo{
		Sender:         peer.Sender,
		Subnet:         subnet,
		SubnetStr:      subnetStr,
		DomainSuffixes: domainSuffixes,
		Routes:         routes,
		ClaimedSubnets: displayClaims,
		LastSeen:       time.Now(),
	}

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
			a.Links[i].LegMTU != b.Links[i].LegMTU {
			return false
		}
	}
	return true
}
