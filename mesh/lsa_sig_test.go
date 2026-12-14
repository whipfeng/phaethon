package mesh

import (
	"encoding/json"
	"testing"

	"phaethon/identity"
)

func cloneClaim(c GossipClaimedSubnet) GossipClaimedSubnet {
	out := c
	out.Routes = append([]string(nil), c.Routes...)
	out.Domains = append([]string(nil), c.Domains...)
	out.SignedV3 = append(json.RawMessage(nil), c.SignedV3...)
	out.SigV3 = append([]byte(nil), c.SigV3...)
	out.SignedV4 = append(json.RawMessage(nil), c.SignedV4...)
	out.SigV4 = append([]byte(nil), c.SigV4...)
	out.Neighbors = make([]GossipNeighbor, len(c.Neighbors))
	for i, n := range c.Neighbors {
		out.Neighbors[i] = n
		out.Neighbors[i].Links = append([]GossipLink(nil), n.Links...)
	}
	return out
}

// sigTestSender 让 fake 发送者的 nodeID 与证书 CN 一致。
type sigTestSender struct{ fakePeerSender }

func (s *sigTestSender) GetNodeID() string { return "nodeX" }

func v3Claim(nodeID string, version uint64, subnet string) GossipClaimedSubnet {
	return GossipClaimedSubnet{
		NodeID:  nodeID,
		Version: version,
		Subnet:  subnet,
		Hop:     0,
		Routes:  []string{"10.0.0.0/24", "10.0.1.0/24"},
		Neighbors: []GossipNeighbor{
			{NodeID: "b", Links: []GossipLink{{LocalSeq: 2, RemoteSeq: 3, Cost: 10}}},
			{NodeID: "a", Links: []GossipLink{{LocalSeq: 1, RemoteSeq: 2, Cost: 20}}},
		},
	}
}

// TestCanonicalTopologyLSAV3Deterministic：规范签名体确定性——列表顺序无关，
// 版本/选路字段（含 Cost/MTU）进入签名。
func TestCanonicalTopologyLSAV3Deterministic(t *testing.T) {
	a := v3Claim("nodeX", 5, "203.0.113.0/24")
	b := cloneClaim(a)
	b.Routes = []string{"10.0.1.0/24", "10.0.0.0/24"}
	b.Neighbors = []GossipNeighbor{a.Neighbors[1], a.Neighbors[0]}
	if string(CanonicalTopologyLSAV3(&a)) != string(CanonicalTopologyLSAV3(&b)) {
		t.Fatal("canonical v3 bytes must be order-independent")
	}

	c := cloneClaim(a)
	c.Neighbors[0].Links[0].Cost = 99
	if string(CanonicalTopologyLSAV3(&a)) == string(CanonicalTopologyLSAV3(&c)) {
		t.Fatal("v3 must cover Cost")
	}
	d := cloneClaim(a)
	d.Neighbors[0].Links[0].LegMTU = 1280
	e := cloneClaim(a)
	if string(CanonicalTopologyLSAV3(&d)) == string(CanonicalTopologyLSAV3(&e)) {
		t.Fatal("v3 must cover LegMTU")
	}
	f := cloneClaim(a)
	f.Version = 6
	if string(CanonicalTopologyLSAV3(&a)) == string(CanonicalTopologyLSAV3(&f)) {
		t.Fatal("version must affect signature body")
	}
}

// TestSignVerifyTopologyLSAV3：签发/验签往返 + wire/签名篡改与错误密钥拒绝。
func TestSignVerifyTopologyLSAV3(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "nodeX", caKey, caDER, caPool)
	claim := v3Claim("nodeX", 7, "203.0.113.0/24")
	if err := SignTopologyLSAV3(id.Certificate.PrivateKey, &claim); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if len(claim.SigV3) == 0 || len(claim.SignedV3) == 0 {
		t.Fatal("v3 signature/parent missing")
	}
	body, err := VerifyTopologyLSAV3(&claim, id.Leaf)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if body.Origin != "nodeX" || body.Version != 7 {
		t.Fatalf("signed body = %+v", body)
	}

	// wire 字段改了但 SignedV3 未变 → 拒绝。
	tampered := cloneClaim(claim)
	tampered.Routes = []string{"10.0.9.0/24"}
	if _, err := VerifyTopologyLSAV3(&tampered, id.Leaf); err == nil {
		t.Fatal("tampered wire fields must fail")
	}

	// 其他私钥签的同一 CN 证书 → 拒绝。
	rogue := newTestIdentity(t, "nodeX", caKey, caDER, caPool)
	rogueClaim := v3Claim("nodeX", 7, "203.0.113.0/24")
	if err := SignTopologyLSAV3(rogue.Certificate.PrivateKey, &rogueClaim); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyTopologyLSAV3(&rogueClaim, id.Leaf); err == nil {
		t.Fatal("wrong key must fail")
	}

	// JSON 往返后仍可验签。
	raw, _ := json.Marshal(claim)
	var round GossipClaimedSubnet
	if err := json.Unmarshal(raw, &round); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyTopologyLSAV3(&round, id.Leaf); err != nil {
		t.Fatalf("verify after JSON round trip: %v", err)
	}
}

// TestUpdateGossipVerifiesV3Sig：带证书的 v3 LSA 通过验签；篡改/错误密钥拒绝。
func TestUpdateGossipVerifiesV3Sig(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	self := newTestIdentity(t, "self", caKey, caDER, caPool)
	origin := newTestIdentity(t, "nodeX", caKey, caDER, caPool)
	identity.SetCurrent(self)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	sender := &sigTestSender{fakePeerSender{identityCapable: true}}
	topo.RegisterPeer(sender)

	claim := v3Claim("nodeX", 1, "203.0.113.0/24")
	if err := SignTopologyLSAV3(origin.Certificate.PrivateKey, &claim); err != nil {
		t.Fatal(err)
	}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{
		ClaimedSubnets: []GossipClaimedSubnet{claim},
		Cert:           origin.Certificate.Certificate[0],
	}); !accepted {
		t.Fatal("valid v3 LSA must be accepted")
	}
	if l := topo.GetLSA("nodeX"); l == nil || !l.V3Verified || l.Unverified {
		t.Fatalf("stored LSA = %+v, want V3Verified", l)
	}

	// 篡改 wire 字段（版本 bump 触发处理）→ 拒绝。
	tampered := v3Claim("nodeX", 2, "203.0.113.0/24")
	tampered.Routes = []string{"10.0.9.0/24"}
	tampered.SignedV3 = claim.SignedV3
	tampered.SigV3 = claim.SigV3
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{tampered}}); accepted {
		t.Fatal("tampered v3 LSA must be rejected")
	}
	if l := topo.GetLSA("nodeX"); l == nil || l.Version != 1 {
		t.Fatalf("tampered LSA overwrote stored: %+v", l)
	}
}

// TestUpdateGossipAcceptsUnsignedInOptional：optional 仍接受无 v3 的 LSA 并标记。
func TestUpdateGossipAcceptsUnsignedInOptional(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	self := newTestIdentity(t, "self", caKey, caDER, caPool)
	identity.SetCurrent(self)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	sender := &fakePeerSender{}
	topo.RegisterPeer(sender)
	unsigned := GossipClaimedSubnet{Subnet: "203.0.113.0/24", NodeID: "nodeX", Version: 1, Hop: 0}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{unsigned}}); !accepted {
		t.Fatal("optional should accept unsigned LSA")
	}
	if l := topo.GetLSA("nodeX"); l == nil || !l.Unverified {
		t.Fatalf("unsigned accepted LSA must be Unverified: %+v", l)
	}
}

// TestRequiredModeRejectsUnsignedAlways：required 下无 v3 无条件拒绝。
func TestRequiredModeRejectsUnsignedAlways(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "self", caKey, caDER, caPool)
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	topo.SetIdentityRequired(true)
	sender := &fakePeerSender{}
	topo.RegisterPeer(sender)
	unsigned := GossipClaimedSubnet{Subnet: "203.0.113.0/24", NodeID: "legacy", Version: 1, Hop: 0}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{unsigned}}); accepted {
		t.Fatal("required must reject unsigned LSA")
	}
	if topo.GetLSA("legacy") != nil {
		t.Fatal("rejected LSA must not enter LSDB")
	}
}

// TestRequiredModeRequiresV3AndPurgesLegacy：切 required 清理非 v3；v3 正常入表。
func TestRequiredModeRequiresV3AndPurgesLegacy(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	self := newTestIdentity(t, "self", caKey, caDER, caPool)
	origin := newTestIdentity(t, "nodeX", caKey, caDER, caPool)
	identity.SetCurrent(self)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	sender := &sigTestSender{fakePeerSender{identityCapable: true}}
	topo.RegisterPeer(sender)

	legacy := GossipClaimedSubnet{NodeID: "nodeX", Version: 1, Subnet: "203.0.113.0/24"}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{legacy}, Cert: origin.Certificate.Certificate[0]}); !accepted {
		t.Fatal("optional should accept unsigned LSA")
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
		t.Fatal("required switch must purge non-v3 LSAs")
	}

	signed := v3Claim("nodeX", 2, "203.0.113.0/24")
	if err := SignTopologyLSAV3(origin.Certificate.PrivateKey, &signed); err != nil {
		t.Fatal(err)
	}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{signed}}); !accepted {
		t.Fatal("required should accept valid v3 LSA")
	}
	if l := topo.GetLSA("nodeX"); l == nil || !l.V3Verified || l.Unverified {
		t.Fatalf("stored LSA = %+v, want V3Verified", l)
	}
}

// TestRequiredModeFailsClosedWithoutRoster：required 且无名单时证书拒收。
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

// TestLateCertificateRevalidatesStoredV3LSA：证书晚到时重验已存 v3 LSA。
func TestLateCertificateRevalidatesStoredV3LSA(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	self := newTestIdentity(t, "self", caKey, caDER, caPool)
	origin := newTestIdentity(t, "nodeX", caKey, caDER, caPool)
	identity.SetCurrent(self)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	sender := &sigTestSender{fakePeerSender{identityCapable: true}}
	topo.RegisterPeer(sender)

	claim := v3Claim("nodeX", 1, "203.0.113.0/24")
	if err := SignTopologyLSAV3(origin.Certificate.PrivateKey, &claim); err != nil {
		t.Fatal(err)
	}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{claim}}); !accepted {
		t.Fatal("optional should accept LSA before cert arrives")
	}
	if l := topo.GetLSA("nodeX"); l == nil || !l.Unverified {
		t.Fatalf("pre-cert LSA = %+v, want Unverified", l)
	}
	if err := topo.SetPeerCert("nodeX", origin.Certificate.Certificate[0]); err != nil {
		t.Fatalf("set cert: %v", err)
	}
	if l := topo.GetLSA("nodeX"); l == nil || !l.V3Verified || l.Unverified {
		t.Fatalf("late cert must revalidate: %+v", l)
	}
}

// TestSignedLSARejectsFlatRouteInjection：flat Routes 不能注入 v3 签名 LSA。
func TestSignedLSARejectsFlatRouteInjection(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	self := newTestIdentity(t, "self", caKey, caDER, caPool)
	origin := newTestIdentity(t, "nodeX", caKey, caDER, caPool)
	identity.SetCurrent(self)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	sender := &sigTestSender{fakePeerSender{identityCapable: true}}
	topo.RegisterPeer(sender)

	claim := GossipClaimedSubnet{NodeID: "nodeX", Version: 1, Subnet: "203.0.113.0/24", Hop: 0}
	if err := SignTopologyLSAV3(origin.Certificate.PrivateKey, &claim); err != nil {
		t.Fatal(err)
	}
	info := GossipInfo{
		ClaimedSubnets: []GossipClaimedSubnet{claim},
		Cert:           origin.Certificate.Certificate[0],
		Routes:         []GossipRoute{{Prefix: "10.0.0.0/24", NodeID: "nodeX"}},
	}
	if accepted, _ := topo.UpdateGossip(sender, info); !accepted {
		t.Fatal("signed LSA should be accepted")
	}
	if l := topo.GetLSA("nodeX"); l == nil || len(l.Routes) != 0 {
		t.Fatalf("flat routes injected into signed LSA: %+v", l)
	}
}
