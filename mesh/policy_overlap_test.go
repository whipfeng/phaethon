package mesh

import "testing"

func routeOwners(m *MeshManager, prefix string) []string {
	for _, r := range m.RouteTableRoutes() {
		if r.Prefix.String() != prefix {
			continue
		}
		out := make([]string, 0, len(r.Entries))
		for _, e := range r.Entries {
			out = append(out, e.NodeID)
		}
		return out
	}
	return nil
}

// TestAllowAnyPrefixCannotHijackMeshSubnet：allowAny 下也不能宣告落在 mesh
// 网络内、与他人 subnet 重叠的 prefix；外部前缀（0.0.0.0/0、192.0.2.0/24）
// 仍可作为 egress 路由保留。
func TestAllowAnyPrefixCannotHijackMeshSubnet(t *testing.T) {
	m := newTestMeshManager(t, "self", "100.64.1.0/24", nil)
	installPolicy(t, m.topology, PolicyLSA{Epoch: 1, Entries: []PolicyEntry{
		{NodeID: "self", Subnet: "100.64.1.0/24", AllowAny: true},
		{NodeID: "nodeX", Subnet: "100.64.9.0/24", AllowAny: true},
		{NodeID: "nodeY", Subnet: "100.64.10.0/24", AllowAny: true},
	}})
	sender := newMockPeerSender("nodeX")
	m.topology.RegisterPeer(sender)

	claim := GossipClaimedSubnet{
		Subnet:  "100.64.9.0/24",
		NodeID:  "nodeX",
		Version: 1,
		Hop:     0,
		Routes: []string{
			"100.64.10.0/24",   // 等于 nodeY 的 subnet
			"100.64.10.128/25", // 落在 nodeY subnet 内（更具体，会赢最长前缀）
			"100.64.0.0/16",    // 覆盖 self/nodeX/nodeY
			"192.0.2.0/24",     // 外部前缀，允许
			"0.0.0.0/0",        // 外部默认路由，允许
			"100.64.9.0/24",    // 自己的 subnet，允许
		},
	}
	if accepted, _ := m.topology.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{claim}}); !accepted {
		t.Fatal("LSA with non-overlapping subnet should be accepted")
	}
	m.recomputeRoutes()

	for _, p := range []string{"100.64.10.0/24", "100.64.10.128/25", "100.64.0.0/16"} {
		if owners := routeOwners(m, p); len(owners) != 0 {
			t.Fatalf("%s must be dropped as subnet hijack, owners=%v", p, owners)
		}
	}
	for _, p := range []string{"192.0.2.0/24", "0.0.0.0/0"} {
		owners := routeOwners(m, p)
		if len(owners) != 1 || owners[0] != "nodeX" {
			t.Fatalf("%s owners=%v, want [nodeX]", p, owners)
		}
	}
	if owners := routeOwners(m, "100.64.9.0/24"); len(owners) == 0 {
		t.Fatal("own subnet route must remain")
	}
}

// TestSubnetOverlapRejectedAtIngest：LSA 宣告的 subnet 与另一个节点的授权
// subnet 重叠时整条 LSA 拒绝，避免 route table 出现双 owner 的 mesh 前缀。
func TestSubnetOverlapRejectedAtIngest(t *testing.T) {
	topo := NewTopology("self")
	installPolicy(t, topo, PolicyLSA{Epoch: 1, Entries: []PolicyEntry{
		{NodeID: "nodeY", Subnet: "100.64.10.0/24", AllowAny: true},
	}})
	sender := &fakePeerSender{}
	topo.RegisterPeer(sender)

	claim := GossipClaimedSubnet{Subnet: "100.64.10.0/24", NodeID: "nodeX", Version: 1, Hop: 0}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{claim}}); accepted {
		t.Fatal("overlapping subnet must be rejected at ingest")
	}
	if topo.GetLSA("nodeX") != nil {
		t.Fatal("rejected LSA must not enter LSDB")
	}

	ok := GossipClaimedSubnet{Subnet: "100.64.9.0/24", NodeID: "nodeX", Version: 1, Hop: 0}
	if accepted, _ := topo.UpdateGossip(sender, GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{ok}}); !accepted {
		t.Fatal("non-overlapping subnet should be accepted")
	}
}
