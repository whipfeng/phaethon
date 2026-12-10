package mesh

import (
	"encoding/json"
	"testing"

	"phaethon/db"
	"phaethon/identity"
)

type certSyncTestSender struct {
	*fakePeerSender
}

func (s *certSyncTestSender) SupportsCertSync() bool { return true }

// G3 修订回归：证书束多跳分发——两跳以外 origin 的签名 LSA 必须可验签
// （2026-12-08 全网事故根因：证书自举仅一跳，强制验签拒绝所有多跳中继 LSA）。

type bundleSender struct {
	nodeID           string
	supportsIdentity bool
}

func (s *bundleSender) Send([]byte) error         { return nil }
func (s *bundleSender) SendGossip([]byte)         {}
func (s *bundleSender) SendGossipPull([]byte)     {}
func (s *bundleSender) SendLinkSignal([]byte)     {}
func (s *bundleSender) GossipFields() (bool, int) { return false, 0 }
func (s *bundleSender) LaneAckFields() (bool, bool, bool, []GossipLaneRx, int) {
	return false, false, false, nil, 0
}
func (s *bundleSender) MeshCapable() bool        { return false }
func (s *bundleSender) SupportsIdentity() bool   { return s.supportsIdentity }
func (s *bundleSender) GetNodeID() string        { return s.nodeID }
func (s *bundleSender) GetProxyName() string     { return "" }
func (s *bundleSender) GetLocalSeq() uint16      { return 1 }
func (s *bundleSender) GetRemoteSeq() uint16     { return 2 }
func (s *bundleSender) GetFriendlyName() string  { return s.nodeID }
func (s *bundleSender) HasProxy() bool           { return false }
func (s *bundleSender) GetLegMTU() uint16        { return 0 }
func (s *bundleSender) GetConfirmedPMTU() uint16 { return 0 }
func (s *bundleSender) GetLinkNIC() *LinkNIC     { return nil }

// TestCertBundleEnablesMultiHopVerify：A 签名 LSA → 中继 B（凭证书束学到 A
// 的证书并验签通过）→ 中继 C（同样凭束验签通过）——两跳验签全链路。
func TestCertBundleEnablesMultiHopVerify(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	idA := newTestIdentity(t, "A", caKey, caDER, caPool)
	idC := newTestIdentity(t, "C", caKey, caDER, caPool)
	identity.SetCurrent(idC) // 接收方 C 已部署身份（强制验签语义激活）
	t.Cleanup(func() { identity.SetCurrent(nil) })

	claim := GossipClaimedSubnet{NodeID: "A", Version: 7, Subnet: "203.0.113.0/16", Hop: 1}
	if err := SignTopologyLSAV3(idA.Certificate.PrivateKey, &claim); err != nil {
		t.Fatalf("sign: %v", err)
	}
	aCertDER := idA.Certificate.Certificate[0]

	// 中继 B：收到 A 的帧（含证书束）→ 学到 A 的证书 → 验签通过入库
	topoB := NewTopology("B")
	senderA := &bundleSender{nodeID: "A", supportsIdentity: true}
	topoB.RegisterPeer(senderA)
	info := GossipInfo{
		ClaimedSubnets: []GossipClaimedSubnet{claim},
		Certs:          [][]byte{aCertDER},
	}
	if _, changed := topoB.UpdateGossip(senderA, info); !changed {
		t.Fatal("B must accept A's signed LSA")
	}
	if topoB.PeerCert("A") == nil {
		t.Fatal("B did not learn A's cert from the bundle")
	}
	storedB := topoB.GetLSA("A")
	if storedB == nil || storedB.Unverified {
		t.Fatalf("B stored A's LSA unverified despite bundle cert: %+v", storedB)
	}

	// 中继 C：B 洪泛 A 的 LSA（证书束随帧）→ C 同样凭束验签通过
	topoC := NewTopology("C")
	senderB := &bundleSender{nodeID: "B", supportsIdentity: true}
	topoC.RegisterPeer(senderB)
	relayed := claim
	relayed.Hop = 1
	info2 := GossipInfo{
		ClaimedSubnets: []GossipClaimedSubnet{relayed},
		Certs:          [][]byte{aCertDER},
	}
	if _, changed := topoC.UpdateGossip(senderB, info2); !changed {
		t.Fatal("C must accept the relayed signed LSA")
	}
	if topoC.PeerCert("A") == nil {
		t.Fatal("C did not learn A's cert from the relayed bundle")
	}
	storedC := topoC.GetLSA("A")
	if storedC == nil || storedC.Unverified {
		t.Fatalf("C stored the relayed LSA unverified despite bundle cert: %+v", storedC)
	}
}

// TestCertBundleAbsentFallsBackToUntrusted：无证书束时同一 LSA 退回
// untrusted 接受（混跑语义）——旧缺口行为显式化，不再拒绝。
func TestCertBundleAbsentFallsBackToUntrusted(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	idA := newTestIdentity(t, "A", caKey, caDER, caPool)
	idC := newTestIdentity(t, "C", caKey, caDER, caPool)
	identity.SetCurrent(idC)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	claim := GossipClaimedSubnet{NodeID: "A", Version: 7, Subnet: "203.0.113.0/16", Hop: 1}
	if err := SignTopologyLSAV3(idA.Certificate.PrivateKey, &claim); err != nil {
		t.Fatalf("sign: %v", err)
	}

	topo := NewTopology("C")
	sender := &bundleSender{nodeID: "A", supportsIdentity: true}
	topo.RegisterPeer(sender)
	info := GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{claim}} // 无 Certs
	if _, changed := topo.UpdateGossip(sender, info); !changed {
		t.Fatal("untrusted fallback must still accept the LSA")
	}
	if topo.PeerCert("A") != nil {
		t.Fatal("no bundle: A's cert must NOT be learned")
	}
	stored := topo.GetLSA("A")
	if stored == nil || !stored.Unverified {
		t.Fatalf("missing bundle must store the LSA unverified: %+v", stored)
	}
}

// TestCertBundleValidatesAgainstCA：束内非本 CA 签发的证书拒收。
func TestCertBundleValidatesAgainstCA(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	idC := newTestIdentity(t, "C", caKey, caDER, caPool)
	identity.SetCurrent(idC)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	// 陌生 CA 签发的证书
	rogueKey, rogueDER, _, _ := testCA(t)
	_ = rogueKey
	_ = rogueDER
	_ = caPool

	topo := NewTopology("C")
	if err := topo.setPeerCertFromDER(rogueDER); err == nil {
		t.Fatal("rogue-CA bundle entry must be rejected")
	}
	_ = idC
}

func TestCertDirectoryDigestRequestAndResponse(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	idSelf := newTestIdentity(t, "self", caKey, caDER, caPool)
	idA := newTestIdentity(t, "A", caKey, caDER, caPool)
	identity.SetCurrent(idSelf)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	if err := topo.SetPeerCert("A", idA.Certificate.Certificate[0]); err != nil {
		t.Fatal(err)
	}
	m := &MeshManager{nodeID: "self", topology: topo}
	sender := &certSyncTestSender{fakePeerSender: &fakePeerSender{}}
	fp := certFingerprint(idA.Certificate.Certificate[0])
	advertisedFP := "0000000000000000000000000000000000000000000000000000000000000000"

	m.requestMissingCerts(sender, []CertDigest{{NodeID: "A", Fingerprint: advertisedFP}})
	if len(sender.gossipSent) != 1 {
		t.Fatalf("gossip frames = %d, want request", len(sender.gossipSent))
	}
	var req GossipInfo
	if err := json.Unmarshal(sender.gossipSent[0], &req); err != nil {
		t.Fatal(err)
	}
	if len(req.CertRequests) != 1 || req.CertRequests[0] != "A" || len(req.Certs) != 0 {
		t.Fatalf("request = %+v", req)
	}

	m.requestMissingCerts(sender, []CertDigest{{NodeID: "A", Fingerprint: advertisedFP}})
	if len(sender.gossipSent) != 1 {
		t.Fatal("same digest inside backoff window must not re-request")
	}

	m.respondCertRequests(sender, []string{"A"})
	if len(sender.gossipSent) != 2 {
		t.Fatal("certificate request was not answered")
	}
	var resp GossipInfo
	if err := json.Unmarshal(sender.gossipSent[1], &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Certs) != 1 || certFingerprint(resp.Certs[0]) != fp {
		t.Fatalf("response = %+v, want exactly requested cert", resp)
	}
	if len(resp.CertDigests) == 0 {
		t.Fatal("response should advertise directory digests")
	}
}

func TestCertDirectoryPersistsAndRosterRevokes(t *testing.T) {
	if err := db.Init(t.TempDir() + "/cert-dir.db"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	caKey, caDER, _, caPool := testCA(t)
	self := newTestIdentity(t, "self", caKey, caDER, caPool)
	idA := newTestIdentity(t, "A", caKey, caDER, caPool)
	identity.SetCurrent(self)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	topo := NewTopology("self")
	if err := topo.SetPeerCert("A", idA.Certificate.Certificate[0]); err != nil {
		t.Fatal(err)
	}
	if NewTopology("self").PeerCert("A") == nil {
		t.Fatal("verified certificate did not persist across topology restart")
	}

	topo.mu.Lock()
	topo.lsaTable[lsaKey{typ: LSATypeRoster, origin: RosterOrigin}] = &NodeLSA{
		Type:   LSATypeRoster,
		Origin: RosterOrigin,
		Roster: &RosterLSA{Entries: []RosterEntry{{NodeID: "B", Fingerprint: "deadbeef"}}},
	}
	topo.mu.Unlock()
	if !topo.ReconcileCertsWithRoster() {
		t.Fatal("roster reconciliation must report revoked origin")
	}
	if topo.PeerCert("A") != nil {
		t.Fatal("roster revocation must evict cached certificate")
	}
	if NewTopology("self").PeerCert("A") != nil {
		t.Fatal("revoked certificate must not reload from persistence")
	}
}

func TestRosterPersistsAndAuthorizesPeerFingerprint(t *testing.T) {
	if err := db.Init(t.TempDir() + "/roster-auth.db"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	caKey, caDER, _, caPool := testCA(t)
	identity.SetCurrent(newTestIdentity(t, "self", caKey, caDER, caPool))
	t.Cleanup(func() { identity.SetCurrent(nil) })

	roster := &RosterLSA{Epoch: 1, Entries: []RosterEntry{{NodeID: "nodeX", Fingerprint: "good-fp"}}}
	if err := identity.SignRoster(caKey, roster); err != nil {
		t.Fatal(err)
	}
	topo := NewTopology("self")
	topo.mu.Lock()
	ok, _ := topo.upsertLSALocked(&NodeLSA{
		Type: LSATypeRoster, Origin: RosterOrigin, Version: 1, Roster: roster,
	})
	topo.mu.Unlock()
	if !ok || !topo.PeerAuthorized("nodeX", "good-fp") || topo.PeerAuthorized("nodeX", "bad-fp") {
		t.Fatal("roster authorization mismatch")
	}

	reloaded := NewTopology("self")
	if !reloaded.PeerAuthorized("nodeX", "good-fp") || reloaded.PeerAuthorized("nodeX", "bad-fp") {
		t.Fatal("persisted roster was not loaded for P2P authorization")
	}
}

func TestBootstrapGossipUsesCertDigestsNotBundle(t *testing.T) {
	m := g1Manager(t)
	caKey, caDER, _, caPool := testCA(t)
	identity.SetCurrent(newTestIdentity(t, "self", caKey, caDER, caPool))
	t.Cleanup(func() { identity.SetCurrent(nil) })
	info := m.BuildGossipInfo()
	if len(info.Certs) != 0 {
		t.Fatalf("bootstrap still carries full cert bundle: %d entries", len(info.Certs))
	}
	if len(info.CertDigests) == 0 {
		t.Fatal("bootstrap must advertise certificate digests")
	}
}
