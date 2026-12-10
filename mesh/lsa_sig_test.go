package mesh

import (
	"bytes"
	"encoding/json"
	"testing"

	"phaethon/identity"
)

func cloneClaim(c GossipClaimedSubnet) GossipClaimedSubnet {
	out := c
	out.Routes = append([]string(nil), c.Routes...)
	out.Domains = append([]string(nil), c.Domains...)
	out.Sig = append([]byte(nil), c.Sig...)
	out.SigV2 = append([]byte(nil), c.SigV2...)
	out.SignedV3 = append(json.RawMessage(nil), c.SignedV3...)
	out.SigV3 = append([]byte(nil), c.SigV3...)
	out.Neighbors = make([]GossipNeighbor, len(c.Neighbors))
	for i, n := range c.Neighbors {
		out.Neighbors[i] = n
		out.Neighbors[i].Links = append([]GossipLink(nil), n.Links...)
	}
	return out
}

// TestCanonicalTopologyLSADeterministic：规范签名体确定性——邻居顺序无关、
// 质量字段（RTT/丢包）不参与签名（它们每 ping 周期变化且不触发重洪泛）。
func TestCanonicalTopologyLSADeterministic(t *testing.T) {
	a := GossipClaimedSubnet{
		NodeID:  "nodeX",
		Version: 5,
		Subnet:  "203.0.113.0/16",
		Routes:  []string{"10.0.0.0/24", "10.0.1.0/24"},
		Neighbors: []GossipNeighbor{
			{NodeID: "b", Links: []GossipLink{{LocalSeq: 2, RemoteSeq: 3}}},
			{NodeID: "a", Links: []GossipLink{{LocalSeq: 1, RemoteSeq: 2}}},
		},
	}
	b := a
	b.Routes = []string{"10.0.1.0/24", "10.0.0.0/24"}              // 顺序不同
	b.Neighbors = []GossipNeighbor{a.Neighbors[1], a.Neighbors[0]} // 顺序不同
	if string(CanonicalTopologyLSA(&a)) != string(CanonicalTopologyLSA(&b)) {
		t.Fatal("canonical bytes must be order-independent")
	}

	c := cloneClaim(a)
	c.Neighbors[0].Links[0].SRTT = 42.0 // v1 质量字段不进签名
	if string(CanonicalTopologyLSA(&a)) != string(CanonicalTopologyLSA(&c)) {
		t.Fatal("v1 quality fields must not affect signature body")
	}

	d := cloneClaim(a)
	d.Version = 6
	if string(CanonicalTopologyLSA(&a)) == string(CanonicalTopologyLSA(&d)) {
		t.Fatal("version must affect signature body")
	}

	v2a := cloneClaim(a)
	v2a.Neighbors[0].Links[0].Cost = 20
	v2b := cloneClaim(v2a)
	v2b.Neighbors[0].Links[0].LegMTU = 1280
	if string(CanonicalTopologyLSAV2(&v2a)) == string(CanonicalTopologyLSAV2(&v2b)) {
		t.Fatal("v2 must cover Cost and LegMTU")
	}
	v2c := cloneClaim(v2a)
	v2c.Neighbors[0].Links[0].SRTT = 42
	if string(CanonicalTopologyLSAV2(&v2a)) == string(CanonicalTopologyLSAV2(&v2c)) {
		t.Fatal("v2 must cover legacy cost-fallback quality fields")
	}
}

// TestSignVerifyTopologyLSA：签发/验签往返 + 篡改检测。
func TestSignVerifyTopologyLSA(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "nodeX", caKey, caDER, caPool)
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	claim := GossipClaimedSubnet{
		NodeID:  "nodeX",
		Version: 5,
		Subnet:  "203.0.113.0/16",
		Routes:  []string{"10.0.0.0/24"},
	}
	if err := SignTopologyLSA(id.Certificate.PrivateKey, &claim); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if len(claim.Sig) == 0 {
		t.Fatal("signature missing")
	}

	// 用 origin 证书验签（证书经 CA 链验证后作为可信公钥来源）。
	originCert := id.Leaf
	if err := VerifyTopologyLSA(&claim, originCert); err != nil {
		t.Fatalf("verify: %v", err)
	}

	// 篡改内容 → 验签失败。
	tampered := claim
	tampered.Routes = []string{"10.0.9.0/24"}
	if err := VerifyTopologyLSA(&tampered, originCert); err == nil {
		t.Fatal("tampered LSA must fail verification")
	}

	// 冒充者（另一节点私钥签 nodeX 的 LSA）→ 验签失败。
	rogue := newTestIdentity(t, "rogue", caKey, caDER, caPool)
	rogueClaim := claim
	if err := SignTopologyLSA(rogue.Certificate.PrivateKey, &rogueClaim); err != nil {
		t.Fatalf("rogue sign: %v", err)
	}
	if err := VerifyTopologyLSA(&rogueClaim, originCert); err == nil {
		t.Fatal("LSA signed by wrong key must fail (冒充检测)")
	}
}

func TestDualSignCostTamperOnlyBreaksV2(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "nodeX", caKey, caDER, caPool)
	claim := GossipClaimedSubnet{
		NodeID:  "nodeX",
		Version: 1,
		Subnet:  "203.0.113.0/16",
		Neighbors: []GossipNeighbor{{
			NodeID: "peer",
			Links:  []GossipLink{{LocalSeq: 1, RemoteSeq: 2, Cost: 20, LegMTU: 1280}},
		}},
	}
	if err := SignTopologyLSA(id.Certificate.PrivateKey, &claim); err != nil {
		t.Fatal(err)
	}
	if err := SignTopologyLSAV2(id.Certificate.PrivateKey, &claim); err != nil {
		t.Fatal(err)
	}
	if err := VerifyTopologyLSA(&claim, id.Leaf); err != nil {
		t.Fatalf("v1 verify: %v", err)
	}
	if err := VerifyTopologyLSAV2(&claim, id.Leaf); err != nil {
		t.Fatalf("v2 verify: %v", err)
	}
	tampered := cloneClaim(claim)
	tampered.Neighbors[0].Links[0].Cost = 1
	if err := VerifyTopologyLSA(&tampered, id.Leaf); err != nil {
		t.Fatalf("v1 intentionally excludes Cost: %v", err)
	}
	if err := VerifyTopologyLSAV2(&tampered, id.Leaf); err == nil {
		t.Fatal("v2 must reject Cost tampering")
	}
}

func TestDualSignV3SignedParent(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "nodeX", caKey, caDER, caPool)
	claim := GossipClaimedSubnet{
		NodeID:  "nodeX",
		Version: 3,
		Subnet:  "203.0.113.0/16",
		Routes:  []string{"10.0.0.0/8"},
		Neighbors: []GossipNeighbor{{
			NodeID: "peer",
			Links:  []GossipLink{{LocalSeq: 1, RemoteSeq: 2, Cost: 20, LegMTU: 1280}},
		}},
	}
	if err := SignTopologyLSAV2(id.Certificate.PrivateKey, &claim); err != nil {
		t.Fatal(err)
	}
	if err := SignTopologyLSAV3(id.Certificate.PrivateKey, &claim); err != nil {
		t.Fatal(err)
	}
	if err := VerifyTopologyLSAV2(&claim, id.Leaf); err != nil {
		t.Fatalf("v2 dual-sign verify: %v", err)
	}
	body, err := VerifyTopologyLSAV3(&claim, id.Leaf)
	if err != nil {
		t.Fatalf("v3 verify: %v", err)
	}
	if body.Format != "lsatop3" || body.Origin != "nodeX" || len(body.Neighbors) != 1 {
		t.Fatalf("v3 signed parent = %+v", body)
	}

	// Cost/LegMTU are inside the signed parent: wire tampering must fail.
	tampered := cloneClaim(claim)
	tampered.Neighbors[0].Links[0].LegMTU = 1400
	if _, err := VerifyTopologyLSAV3(&tampered, id.Leaf); err == nil {
		t.Fatal("v3 must reject wire LegMTU tampering")
	}

	// The blob itself is signed.
	bad := cloneClaim(claim)
	bad.SignedV3[0] ^= 0xff
	if _, err := VerifyTopologyLSAV3(&bad, id.Leaf); err == nil {
		t.Fatal("v3 must reject Signed parent tampering")
	}

	// The outer wire fields must match the signed parent.
	wireBad := cloneClaim(claim)
	wireBad.Routes = []string{"192.0.2.0/24"}
	if _, err := VerifyTopologyLSAV3(&wireBad, id.Leaf); err == nil {
		t.Fatal("v3 must reject wire/blob routing mismatch")
	}
}

func TestGossipClaimV3JSONRoundTrip(t *testing.T) {
	claim := GossipClaimedSubnet{
		NodeID:   "A",
		Version:  1,
		SignedV3: json.RawMessage(`{"format":"lsatop3"}`),
		SigV3:    []byte{1, 2, 3},
	}
	b, err := json.Marshal(claim)
	if err != nil {
		t.Fatal(err)
	}
	var out GossipClaimedSubnet
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.SignedV3, claim.SignedV3) || !bytes.Equal(out.SigV3, claim.SigV3) {
		t.Fatal("relay JSON round-trip must preserve SignedV3/SigV3")
	}
}

// sigTestSender 让 fake 发送者的 nodeID 与证书 CN 一致（真实语义：info.Cert
// 必须与发送者身份匹配，CN 核对在 SetPeerCert 强制）。
type sigTestSender struct{ fakePeerSender }

func (s *sigTestSender) GetNodeID() string { return "nodeX" }

// TestUpdateGossipVerifiesLSASig：端到端——证书随 gossip 分发入缓存后，
// 签名 LSA 被接受、被篡改的同号 LSA 被拒（设计 §7）。
func TestUpdateGossipVerifiesLSASig(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "nodeX", caKey, caDER, caPool)
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	sender := &sigTestSender{fakePeerSender{}}
	topo.RegisterPeer(sender)

	claim := GossipClaimedSubnet{
		Subnet:  "203.0.113.0/16",
		NodeID:  "nodeX",
		Version: 1,
		Hop:     0,
		Routes:  []string{"10.0.0.0/24"},
	}
	if err := SignTopologyLSA(id.Certificate.PrivateKey, &claim); err != nil {
		t.Fatalf("sign: %v", err)
	}
	info := GossipInfo{
		ClaimedSubnets: []GossipClaimedSubnet{claim},
		Cert:           id.Certificate.Certificate[0],
	}
	if accepted, _ := topo.UpdateGossip(sender, info); !accepted {
		t.Fatal("signed LSA should be accepted")
	}
	if l := topo.GetLSA("nodeX"); l == nil || l.Version != 1 {
		t.Fatalf("stored LSA = %+v", l)
	}

	// 同私钥签新版本 → 接受（内容升级）。
	claim2 := claim
	claim2.Version = 2
	if err := SignTopologyLSA(id.Certificate.PrivateKey, &claim2); err != nil {
		t.Fatalf("sign v2: %v", err)
	}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{claim2}}); !accepted {
		t.Fatal("signed v2 LSA should be accepted")
	}

	// 篡改：新版本内容改动但签名是旧的（内容与签名不符）→ 拒绝。
	tampered := claim2
	tampered.Version = 3
	tampered.Routes = []string{"10.0.66.0/24"} // 内容改了，Sig 仍是 v2 的
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{tampered}}); accepted {
		t.Fatal("tampered LSA must be rejected")
	}
	if l := topo.GetLSA("nodeX"); l.Version != 2 {
		t.Fatalf("LSA version = %d, want 2（篡改版本不得入 LSDB）", l.Version)
	}
}

// TestUpdateGossipAcceptsUnsignedInOptional：旧版本节点（无签名 LSA）在
// optional 混跑期仍被接受（向后兼容；required 模式在 S9 收紧）。
func TestUpdateGossipAcceptsUnsignedInOptional(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "self", caKey, caDER, caPool)
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	sender := &fakePeerSender{}
	topo.RegisterPeer(sender)

	legacy := GossipClaimedSubnet{
		Subnet:  "203.0.113.0/16",
		NodeID:  "legacy",
		Version: 1,
		Hop:     0,
	}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{legacy}}); !accepted {
		t.Fatal("unsigned legacy LSA must be accepted in optional mode")
	}
	l := topo.GetLSA("legacy")
	if l == nil || !l.Unverified {
		t.Fatalf("legacy LSA must be marked Unverified: %+v", l)
	}
	origins := topo.UnverifiedOrigins()
	if len(origins) != 1 || origins[0] != "legacy" {
		t.Fatalf("UnverifiedOrigins = %v, want [legacy]", origins)
	}
}

// TestUpdateGossipAcceptsUnsignedWhenBothCapable：optional 混跑（设计 §10 步二
// 修订 2026-12-08）——双方都有身份能力时验不过的 LSA 也 untrusted 接受，不再
// 拒绝：强制验签在证书仅一跳自举的现实下会拒绝所有多跳中继 LSA（2026-12-08
// 全网事故根因）。required 模式（步三）才无条件拒绝。
func TestUpdateGossipAcceptsUnsignedWhenBothCapable(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "self", caKey, caDER, caPool)
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	sender := &sigTestSender{fakePeerSender{identityCapable: true}}
	topo.RegisterPeer(sender)

	unsigned := GossipClaimedSubnet{
		Subnet:  "203.0.113.0/16",
		NodeID:  "nodeX",
		Version: 1,
		Hop:     0,
	}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{unsigned}}); !accepted {
		t.Fatal("unsigned LSA from identity-capable peer must be accepted UNVERIFIED（混跑语义）")
	}
	l := topo.GetLSA("nodeX")
	if l == nil || !l.Unverified {
		t.Fatalf("unverified-accepted LSA must be marked Unverified: %+v", l)
	}

	// 同一对端改发签名 LSA → 立即恢复验签通过（协商语义按帧生效；
	// 签名/内容变化必须伴随版本 bump——版本门控防重放不变）。
	signed := unsigned
	signed.Version = 2
	idX := newTestIdentity(t, "nodeX", caKey, caDER, caPool)
	if err := SignTopologyLSA(idX.Certificate.PrivateKey, &signed); err != nil {
		t.Fatalf("sign: %v", err)
	}
	info := GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{signed}, Cert: idX.Certificate.Certificate[0]}
	if accepted, _ := topo.UpdateGossip(sender, info); !accepted {
		t.Fatal("signed LSA from capable peer must be accepted")
	}
	if l := topo.GetLSA("nodeX"); l.Unverified {
		t.Fatal("verified LSA must not be marked Unverified")
	}
}

// TestRequiredModeRejectsUnsignedAlways：required 模式（设计 §10 步三）下
// 未验签 LSA 无条件拒绝——即使对端是旧版本节点。
func TestRequiredModeRejectsUnsignedAlways(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "self", caKey, caDER, caPool)
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	topo.SetIdentityRequired(true)
	sender := &fakePeerSender{} // legacy：不声明 identity 能力
	topo.RegisterPeer(sender)

	unsigned := GossipClaimedSubnet{
		Subnet:  "203.0.113.0/16",
		NodeID:  "legacy",
		Version: 1,
		Hop:     0,
	}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{unsigned}}); accepted {
		t.Fatal("required mode must reject unsigned LSA even from legacy peer")
	}
	if topo.GetLSA("legacy") != nil {
		t.Fatal("rejected LSA must not enter LSDB")
	}

	// optional 切回：同样的 LSA 被接受（热切换语义）。
	topo.SetIdentityRequired(false)
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{unsigned}}); !accepted {
		t.Fatal("optional mode should accept legacy LSA")
	}
}

func TestRequiredModeRequiresV2AndPurgesLegacy(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	self := newTestIdentity(t, "self", caKey, caDER, caPool)
	identity.SetCurrent(self)
	t.Cleanup(func() { identity.SetCurrent(nil) })
	origin := newTestIdentity(t, "nodeX", caKey, caDER, caPool)

	topo := NewTopology("self")
	sender := &sigTestSender{fakePeerSender{identityCapable: true}}
	topo.RegisterPeer(sender)
	legacy := GossipClaimedSubnet{NodeID: "nodeX", Version: 1, Subnet: "203.0.113.0/16"}
	if err := SignTopologyLSA(origin.Certificate.PrivateKey, &legacy); err != nil {
		t.Fatal(err)
	}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{legacy}, Cert: origin.Certificate.Certificate[0]}); !accepted {
		t.Fatal("optional should accept v1-only LSA")
	}
	if l := topo.GetLSA("nodeX"); l == nil || l.V2Verified {
		t.Fatalf("v1-only LSA must be stored without v2 verification: %+v", l)
	}
	topo.mu.Lock()
	topo.lsaTable[lsaKey{typ: LSATypeRoster, origin: RosterOrigin}] = &NodeLSA{
		Type:   LSATypeRoster,
		Origin: RosterOrigin,
		Roster: &RosterLSA{Entries: []RosterEntry{{NodeID: "nodeX", Fingerprint: certFingerprint(origin.Certificate.Certificate[0])}}},
	}
	topo.mu.Unlock()

	topo.SetIdentityRequired(true)
	if l := topo.GetLSA("nodeX"); l != nil {
		t.Fatal("required switch must purge non-v2 LSAs")
	}

	signedV2 := legacy
	signedV2.Version = 2
	if err := SignTopologyLSA(origin.Certificate.PrivateKey, &signedV2); err != nil {
		t.Fatal(err)
	}
	if err := SignTopologyLSAV2(origin.Certificate.PrivateKey, &signedV2); err != nil {
		t.Fatal(err)
	}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{signedV2}}); !accepted {
		t.Fatal("required should accept valid v2 LSA")
	}
	l := topo.GetLSA("nodeX")
	if l == nil || !l.V2Verified || l.Unverified {
		t.Fatalf("stored LSA = %+v, want V2Verified and verified", l)
	}
}

func TestRequiredModeFailsClosedWithoutRoster(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	self := newTestIdentity(t, "self", caKey, caDER, caPool)
	origin := newTestIdentity(t, "nodeX", caKey, caDER, caPool)
	identity.SetCurrent(self)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	topo.SetIdentityRequired(true)
	if err := topo.SetPeerCert("nodeX", origin.Certificate.Certificate[0]); err == nil {
		t.Fatal("required mode without roster must reject peer certificates")
	}
	if topo.PeerCert("nodeX") != nil {
		t.Fatal("rejected certificate must not enter cache")
	}
}

func TestLateCertificateRevalidatesStoredV2LSA(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	self := newTestIdentity(t, "self", caKey, caDER, caPool)
	identity.SetCurrent(self)
	t.Cleanup(func() { identity.SetCurrent(nil) })
	origin := newTestIdentity(t, "nodeX", caKey, caDER, caPool)

	topo := NewTopology("self")
	sender := &sigTestSender{fakePeerSender{identityCapable: true}}
	topo.RegisterPeer(sender)
	claim := GossipClaimedSubnet{
		NodeID: "nodeX", Version: 1, Subnet: "203.0.113.0/16",
		Neighbors: []GossipNeighbor{{NodeID: "peer", Links: []GossipLink{{LocalSeq: 1, RemoteSeq: 2, Cost: 20}}}},
	}
	if err := SignTopologyLSA(origin.Certificate.PrivateKey, &claim); err != nil {
		t.Fatal(err)
	}
	if err := SignTopologyLSAV2(origin.Certificate.PrivateKey, &claim); err != nil {
		t.Fatal(err)
	}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{claim}}); !accepted {
		t.Fatal("optional should accept LSA while certificate is still missing")
	}
	if l := topo.GetLSA("nodeX"); l == nil || l.V2Verified || !l.Unverified {
		t.Fatalf("pre-certificate LSA = %+v, want untrusted", l)
	}

	if err := topo.SetPeerCert("nodeX", origin.Certificate.Certificate[0]); err != nil {
		t.Fatal(err)
	}
	if l := topo.GetLSA("nodeX"); l == nil || !l.V2Verified || l.Unverified {
		t.Fatalf("post-certificate LSA = %+v, want v2 verified", l)
	}

	// 证书后到且 v2 验不过（Cost 被改）→ 撤掉旧副本，不能停在 untrusted。
	topo2 := NewTopology("self")
	sender2 := &sigTestSender{fakePeerSender{identityCapable: true}}
	topo2.RegisterPeer(sender2)
	tampered := cloneClaim(claim)
	tampered.Neighbors[0].Links[0].Cost = 1
	if accepted, _ := topo2.UpdateGossip(sender2, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{tampered}}); !accepted {
		t.Fatal("optional should accept untrusted copy before cert")
	}
	if err := topo2.SetPeerCert("nodeX", origin.Certificate.Certificate[0]); err != nil {
		t.Fatal(err)
	}
	if l := topo2.GetLSA("nodeX"); l != nil {
		t.Fatalf("tampered LSA survived certificate arrival: %+v", l)
	}
}

func TestSignedLSARejectsFlatRouteInjection(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	self := newTestIdentity(t, "self", caKey, caDER, caPool)
	identity.SetCurrent(self)
	t.Cleanup(func() { identity.SetCurrent(nil) })
	origin := newTestIdentity(t, "nodeX", caKey, caDER, caPool)

	topo := NewTopology("self")
	sender := &sigTestSender{fakePeerSender{identityCapable: true}}
	topo.RegisterPeer(sender)
	claim := GossipClaimedSubnet{NodeID: "nodeX", Version: 1, Subnet: "203.0.113.0/16"}
	if err := SignTopologyLSA(origin.Certificate.PrivateKey, &claim); err != nil {
		t.Fatal(err)
	}
	if err := SignTopologyLSAV2(origin.Certificate.PrivateKey, &claim); err != nil {
		t.Fatal(err)
	}
	info := GossipInfo{
		ClaimedSubnets: []GossipClaimedSubnet{claim},
		Routes:         []GossipRoute{{NodeID: "nodeX", Prefix: "10.99.0.0/16"}},
		Cert:           origin.Certificate.Certificate[0],
	}
	if accepted, _ := topo.UpdateGossip(sender, info); !accepted {
		t.Fatal("valid dual-signed LSA should be accepted")
	}
	if l := topo.GetLSA("nodeX"); len(l.Routes) != 0 {
		t.Fatalf("unsigned flat routes injected into signed LSA: %v", l.Routes)
	}
}
