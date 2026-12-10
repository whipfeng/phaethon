// 拓扑 LSA 原始作者签名（设计 docs/plans/mesh-node-identity-pki-design.md §7）：
// origin 用自己的节点私钥对 LSA 内容签名，转发者原样搬运、改一字节即失效；
// 接收方用 origin 证书（随 gossip 分发 + CA 链验证 + CN/名单核对）验签。
// 可选混跑期无签名 LSA 仍接受（明示 untrusted），required 模式（S9）将拒绝。
package mesh

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// CapabilityIdentity 声明本节点已部署身份（签名/验签能力），S7 协商用。
const CapabilityIdentity = "identity"

// CanonicalTopologyLSA 拓扑 LSA（线上 GossipClaimedSubnet 形式）的规范签名体：
// "lsatop1|" origin "\x1f" version(BE8) "\x1f" subnet "\x1f" routes("\n") "\x1f"
// domains("\n") "\x1f" neighbors("node:local:remote\n"，按 nodeID+seq 排序)。
// 质量字段（RTT/丢包等）不进签名——它们每个 ping 周期变化且不触发重洪泛。
func CanonicalTopologyLSA(c *GossipClaimedSubnet) []byte {
	routes := append([]string(nil), c.Routes...)
	sort.Strings(routes)
	domains := append([]string(nil), c.Domains...)
	sort.Strings(domains)

	type linkKey struct {
		node          string
		local, remote uint16
	}
	links := make([]linkKey, 0, len(c.Neighbors))
	for _, n := range c.Neighbors {
		for _, gk := range n.Links {
			links = append(links, linkKey{n.NodeID, gk.LocalSeq, gk.RemoteSeq})
		}
	}
	sort.Slice(links, func(i, j int) bool {
		if links[i].node != links[j].node {
			return links[i].node < links[j].node
		}
		if links[i].local != links[j].local {
			return links[i].local < links[j].local
		}
		return links[i].remote < links[j].remote
	})

	var ver [8]byte
	binary.BigEndian.PutUint64(ver[:], c.Version)
	out := make([]byte, 0, 128)
	out = append(out, "lsatop1|"...)
	out = append(out, c.NodeID...)
	out = append(out, 0x1f)
	out = append(out, ver[:]...)
	out = append(out, 0x1f)
	out = append(out, c.Subnet...)
	out = append(out, 0x1f)
	out = append(out, []byte(strings.Join(routes, "\n"))...)
	out = append(out, 0x1f)
	out = append(out, []byte(strings.Join(domains, "\n"))...)
	out = append(out, 0x1f)
	for _, k := range links {
		out = append(out, fmt.Sprintf("%s:%d:%d\n", k.node, k.local, k.remote)...)
	}
	return out
}

// CanonicalTopologyLSAV2 returns the domain-separated, deterministic encoding
// of every origin-owned field that can affect routing. Relay state (Hop) and
// signature fields are excluded. GossipNeighbor/GossipLink contain no maps, so
// their JSON representation is canonical after sorting the outer lists.
func CanonicalTopologyLSAV2(c *GossipClaimedSubnet) []byte {
	routes := append([]string(nil), c.Routes...)
	domains := append([]string(nil), c.Domains...)
	sort.Strings(routes)
	sort.Strings(domains)
	neighbors := append([]GossipNeighbor(nil), c.Neighbors...)
	for i := range neighbors {
		links := append([]GossipLink(nil), neighbors[i].Links...)
		sort.Slice(links, func(a, b int) bool {
			ka, _ := json.Marshal(links[a])
			kb, _ := json.Marshal(links[b])
			return string(ka) < string(kb)
		})
		neighbors[i].Links = links
	}
	sort.Slice(neighbors, func(i, j int) bool { return neighbors[i].NodeID < neighbors[j].NodeID })
	body := struct {
		Format    string           `json:"format"`
		Origin    string           `json:"origin"`
		Version   uint64           `json:"version"`
		Subnet    string           `json:"subnet"`
		Routes    []string         `json:"routes"`
		Domains   []string         `json:"domains"`
		Neighbors []GossipNeighbor `json:"neighbors"`
	}{"lsatop2", c.NodeID, c.Version, c.Subnet, routes, domains, neighbors}
	out, _ := json.Marshal(body)
	return out
}

// SignTopologyLSAV2 signs all routable LSA content, including Cost and MTU.
func SignTopologyLSAV2(key crypto.PrivateKey, c *GossipClaimedSubnet) error {
	ecKey, ok := key.(*ecdsa.PrivateKey)
	if !ok {
		return fmt.Errorf("identity: LSA v2 签名需要 ECDSA 私钥，得到 %T", key)
	}
	digest := sha256.Sum256(CanonicalTopologyLSAV2(c))
	sig, err := ecdsa.SignASN1(rand.Reader, ecKey, digest[:])
	if err != nil {
		return fmt.Errorf("sign LSA v2: %w", err)
	}
	c.SigV2 = sig
	return nil
}

// signedTopologyV3 is the v3 signed parent. It is serialized once, stored as
// SignedV3 and relayed verbatim; the signature covers this whole blob. New
// signed fields go under this parent (see the field-addition policy in
// docs/plans/mesh-node-identity-pki-design.md §7).
type signedTopologyV3 struct {
	Format    string           `json:"format"`
	Origin    string           `json:"origin"`
	Version   uint64           `json:"version"`
	Subnet    string           `json:"subnet"`
	Routes    []string         `json:"routes"`
	Domains   []string         `json:"domains"`
	Neighbors []GossipNeighbor `json:"neighbors"`
}

// CanonicalTopologyLSAV3 returns the deterministic v3 signed-parent blob.
// Relays must preserve these bytes; verifiers hash the blob as-is.
func CanonicalTopologyLSAV3(c *GossipClaimedSubnet) []byte {
	routes := append([]string(nil), c.Routes...)
	domains := append([]string(nil), c.Domains...)
	sort.Strings(routes)
	sort.Strings(domains)
	neighbors := append([]GossipNeighbor(nil), c.Neighbors...)
	for i := range neighbors {
		links := append([]GossipLink(nil), neighbors[i].Links...)
		sort.Slice(links, func(a, b int) bool {
			ka, _ := json.Marshal(links[a])
			kb, _ := json.Marshal(links[b])
			return string(ka) < string(kb)
		})
		neighbors[i].Links = links
	}
	sort.Slice(neighbors, func(i, j int) bool { return neighbors[i].NodeID < neighbors[j].NodeID })
	body := signedTopologyV3{
		Format: "lsatop3", Origin: c.NodeID, Version: c.Version,
		Subnet: c.Subnet, Routes: routes, Domains: domains, Neighbors: neighbors,
	}
	out, _ := json.Marshal(body)
	return out
}

// SignTopologyLSAV3 builds and signs the v3 signed-parent blob. The caller also
// signs v2 for old nodes (dual-sign during migration).
func SignTopologyLSAV3(key crypto.PrivateKey, c *GossipClaimedSubnet) error {
	ecKey, ok := key.(*ecdsa.PrivateKey)
	if !ok {
		return fmt.Errorf("identity: LSA v3 签名需要 ECDSA 私钥，得到 %T", key)
	}
	blob := CanonicalTopologyLSAV3(c)
	digest := sha256.Sum256(blob)
	sig, err := ecdsa.SignASN1(rand.Reader, ecKey, digest[:])
	if err != nil {
		return fmt.Errorf("sign LSA v3: %w", err)
	}
	c.SignedV3 = append(json.RawMessage(nil), blob...)
	c.SigV3 = sig
	return nil
}

// VerifyTopologyLSAV3 verifies the v3 signature over the exact SignedV3 blob
// and ensures the wire fields still match that blob (a relay cannot swap the
// outer routing fields while keeping a valid blob). It returns the parsed
// signed parent for the caller.
func VerifyTopologyLSAV3(c *GossipClaimedSubnet, originCert *x509.Certificate) (*signedTopologyV3, error) {
	if c == nil || len(c.SignedV3) == 0 {
		return nil, fmt.Errorf("identity: LSA 缺少 v3 Signed 父字段")
	}
	if len(c.SigV3) == 0 {
		return nil, fmt.Errorf("identity: LSA 缺少 v3 签名")
	}
	if originCert == nil {
		return nil, fmt.Errorf("identity: origin 证书缺失")
	}
	pub, ok := originCert.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("identity: origin 证书密钥 %T 非 ECDSA", originCert.PublicKey)
	}
	digest := sha256.Sum256(c.SignedV3)
	if !ecdsa.VerifyASN1(pub, digest[:], c.SigV3) {
		return nil, fmt.Errorf("identity: LSA v3 签名验证失败（Signed 父字段被篡改？）")
	}
	if want := CanonicalTopologyLSAV3(c); !bytes.Equal(want, c.SignedV3) {
		return nil, fmt.Errorf("identity: LSA v3 Signed 父字段与 wire 选路字段不一致")
	}
	var body signedTopologyV3
	if err := json.Unmarshal(c.SignedV3, &body); err != nil {
		return nil, fmt.Errorf("identity: LSA v3 Signed 父字段解析失败: %w", err)
	}
	return &body, nil
}

// VerifyTopologyLSAV2 verifies the complete routable LSA against its origin.
func VerifyTopologyLSAV2(c *GossipClaimedSubnet, originCert *x509.Certificate) error {
	if c == nil || len(c.SigV2) == 0 {
		return fmt.Errorf("identity: LSA 缺少 v2 签名")
	}
	if originCert == nil {
		return fmt.Errorf("identity: origin 证书缺失")
	}
	pub, ok := originCert.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return fmt.Errorf("identity: origin 证书密钥 %T 非 ECDSA", originCert.PublicKey)
	}
	digest := sha256.Sum256(CanonicalTopologyLSAV2(c))
	if !ecdsa.VerifyASN1(pub, digest[:], c.SigV2) {
		return fmt.Errorf("identity: LSA v2 签名验证失败（选路内容被篡改？）")
	}
	return nil
}

// SignTopologyLSA 用 origin 节点私钥（identity/ 节点证书私钥，ECDSA P-256）
// 签名拓扑 LSA，签名写入 c.Sig。
func SignTopologyLSA(key crypto.PrivateKey, c *GossipClaimedSubnet) error {
	ecKey, ok := key.(*ecdsa.PrivateKey)
	if !ok {
		return fmt.Errorf("identity: LSA 签名需要 ECDSA 私钥，得到 %T", key)
	}
	digest := sha256.Sum256(CanonicalTopologyLSA(c))
	sig, err := ecdsa.SignASN1(rand.Reader, ecKey, digest[:])
	if err != nil {
		return fmt.Errorf("sign LSA: %w", err)
	}
	c.Sig = sig
	return nil
}

// VerifyTopologyLSA 用 origin 证书公钥验签拓扑 LSA。
func VerifyTopologyLSA(c *GossipClaimedSubnet, originCert *x509.Certificate) error {
	if c == nil || len(c.Sig) == 0 {
		return fmt.Errorf("identity: LSA 无签名")
	}
	if originCert == nil {
		return fmt.Errorf("identity: origin 证书缺失")
	}
	pub, ok := originCert.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return fmt.Errorf("identity: origin 证书密钥 %T 非 ECDSA", originCert.PublicKey)
	}
	digest := sha256.Sum256(CanonicalTopologyLSA(c))
	if !ecdsa.VerifyASN1(pub, digest[:], c.Sig) {
		return fmt.Errorf("identity: LSA 签名验证失败（内容被篡改？）")
	}
	return nil
}
