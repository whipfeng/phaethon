package mesh

import "testing"

// TestResolveConsoleDomainToLIP：nodeID.phn 必须解析为目标 subnet+9（LIP），
// 不走 fakeIP；未知节点/非 .phn 域名不命中。
func TestResolveConsoleDomainToLIP(t *testing.T) {
	m := newTestMeshManager(t, "self", "100.64.1.0/24", nil)
	sender := newMockPeerSender("nodeY")
	m.topology.RegisterPeer(sender)
	if _, accepted := m.topology.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{{
		Subnet: "100.64.2.0/24", NodeID: "nodeY", Version: 1, Hop: 0,
	}}}); !accepted {
		t.Fatal("nodeY LSA should be accepted")
	}
	m.recomputeRoutes()

	if got := m.resolveConsoleDomain("nodeY.phn"); got == nil || got.String() != "100.64.2.9" {
		t.Fatalf("nodeY.phn = %v, want 100.64.2.9", got)
	}
	if got := m.resolveConsoleDomain("SELF.PHN."); got == nil || got.String() != "100.64.1.9" {
		t.Fatalf("self.phn = %v, want 100.64.1.9", got)
	}
	if got := m.resolveConsoleDomain("unknown.phn"); got != nil {
		t.Fatalf("unknown.phn = %v, want nil", got)
	}
	if got := m.resolveConsoleDomain("nodeY.example"); got != nil {
		t.Fatalf("nodeY.example = %v, want nil", got)
	}
}
