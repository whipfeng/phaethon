// 拓扑 LSA 原始作者签名（设计 docs/plans/mesh-node-identity-pki-design.md §7）：
// origin 用自己的节点私钥对 LSA 内容签名，转发者原样搬运、改一字节即失效；
// 接收方用 origin 证书（随 gossip 分发 + CA 链验证 + CN/名单核对）验签。
//
// v56 起只保留 v3 签名父字段：v1/v2 的兼容签名与回退已移除。
package mesh

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"sort"
)

// CapabilityIdentity 声明本节点已部署身份（签名/验签能力），S7 协商用。
const CapabilityIdentity = "identity"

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
//
// v3 has no capacity field, so it projects every link's CapacityBps to zero.
// That projection is what lets an upgraded origin keep signing a v3 blob that
// an old verifier (which knows nothing about capacity) still accepts.
func CanonicalTopologyLSAV3(c *GossipClaimedSubnet) []byte {
	return canonicalTopologyBlob(c, "lsatop3", false)
}

// CanonicalTopologyLSAV4 is the capacity-bearing signed parent
// (docs/plans/mesh-link-capacity-routing.md §5). Capacity is directional and
// origin-authoritative, so it must be covered by the signature; a relay that
// rewrites it invalidates the blob.
func CanonicalTopologyLSAV4(c *GossipClaimedSubnet) []byte {
	return canonicalTopologyBlob(c, "lsatop4", true)
}

func canonicalTopologyBlob(c *GossipClaimedSubnet, format string, keepCapacity bool) []byte {
	routes := append([]string(nil), c.Routes...)
	domains := append([]string(nil), c.Domains...)
	sort.Strings(routes)
	sort.Strings(domains)
	neighbors := make([]GossipNeighbor, len(c.Neighbors))
	for i, nb := range c.Neighbors {
		links := make([]GossipLink, len(nb.Links))
		copy(links, nb.Links)
		if !keepCapacity {
			for j := range links {
				links[j].CapacityBps = 0
			}
		}
		sort.Slice(links, func(a, b int) bool {
			ka, _ := json.Marshal(links[a])
			kb, _ := json.Marshal(links[b])
			return string(ka) < string(kb)
		})
		neighbors[i] = GossipNeighbor{NodeID: nb.NodeID, Links: links}
	}
	sort.Slice(neighbors, func(i, j int) bool { return neighbors[i].NodeID < neighbors[j].NodeID })
	body := signedTopologyV3{
		Format: format, Origin: c.NodeID, Version: c.Version,
		Subnet: c.Subnet, Routes: routes, Domains: domains, Neighbors: neighbors,
	}
	out, _ := json.Marshal(body)
	return out
}

// claimHasCapacity reports whether any link in the advertisement carries a
// capacity value.
func claimHasCapacity(c *GossipClaimedSubnet) bool {
	for _, nb := range c.Neighbors {
		for _, l := range nb.Links {
			if l.CapacityBps > 0 {
				return true
			}
		}
	}
	return false
}

func signTopologyBlob(key crypto.PrivateKey, blob []byte) ([]byte, error) {
	ecKey, ok := key.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("identity: LSA 签名需要 ECDSA 私钥，得到 %T", key)
	}
	digest := sha256.Sum256(blob)
	sig, err := ecdsa.SignASN1(rand.Reader, ecKey, digest[:])
	if err != nil {
		return nil, fmt.Errorf("sign LSA: %w", err)
	}
	return sig, nil
}

// SignTopologyLSA fills both signature generations. v3 is always emitted (the
// capacity projection, for old verifiers); v4 is emitted only when the LSA
// actually carries capacity, so links without a measurement do not pay the
// extra blob.
func SignTopologyLSA(key crypto.PrivateKey, c *GossipClaimedSubnet) error {
	v3 := CanonicalTopologyLSAV3(c)
	sig3, err := signTopologyBlob(key, v3)
	if err != nil {
		return err
	}
	c.SignedV3 = append(json.RawMessage(nil), v3...)
	c.SigV3 = sig3

	if !claimHasCapacity(c) {
		c.SignedV4, c.SigV4 = nil, nil
		return nil
	}
	v4 := CanonicalTopologyLSAV4(c)
	sig4, err := signTopologyBlob(key, v4)
	if err != nil {
		return err
	}
	c.SignedV4 = append(json.RawMessage(nil), v4...)
	c.SigV4 = sig4
	return nil
}

// SignTopologyLSAV3 builds and signs the v3 signed-parent blob only.
func SignTopologyLSAV3(key crypto.PrivateKey, c *GossipClaimedSubnet) error {
	blob := CanonicalTopologyLSAV3(c)
	sig, err := signTopologyBlob(key, blob)
	if err != nil {
		return err
	}
	c.SignedV3 = append(json.RawMessage(nil), blob...)
	c.SigV3 = sig
	return nil
}

// VerifyTopologyLSA verifies the newest signature generation present, falling
// back to v3 for advertisements from nodes that do not advertise capacity. A
// v3-only LSA that carries capacity is rejected: the capacity would be
// unauthenticated, so a relay could attach a forged value to an old signed
// advertisement.
func VerifyTopologyLSA(c *GossipClaimedSubnet, originCert *x509.Certificate) (*signedTopologyV3, error) {
	if c == nil {
		return nil, fmt.Errorf("identity: LSA 为空")
	}
	if originCert == nil {
		return nil, fmt.Errorf("identity: origin 证书缺失")
	}
	pub, ok := originCert.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("identity: origin 证书密钥 %T 非 ECDSA", originCert.PublicKey)
	}
	if len(c.SigV4) > 0 || len(c.SignedV4) > 0 {
		if len(c.SigV4) == 0 || len(c.SignedV4) == 0 {
			return nil, fmt.Errorf("identity: LSA v4 父字段/签名不完整")
		}
		digest := sha256.Sum256(c.SignedV4)
		if !ecdsa.VerifyASN1(pub, digest[:], c.SigV4) {
			return nil, fmt.Errorf("identity: LSA v4 签名验证失败（Signed 父字段被篡改？）")
		}
		if want := CanonicalTopologyLSAV4(c); !bytes.Equal(want, c.SignedV4) {
			return nil, fmt.Errorf("identity: LSA v4 Signed 父字段与 wire 选路字段不一致")
		}
		return parseSignedTopology(c.SignedV4)
	}
	if claimHasCapacity(c) {
		return nil, fmt.Errorf("identity: LSA v3 携带未签名的 capacityBps，拒绝")
	}
	return VerifyTopologyLSAV3(c, originCert)
}

func parseSignedTopology(blob json.RawMessage) (*signedTopologyV3, error) {
	var body signedTopologyV3
	if err := json.Unmarshal(blob, &body); err != nil {
		return nil, fmt.Errorf("identity: LSA Signed 父字段解析失败: %w", err)
	}
	return &body, nil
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
