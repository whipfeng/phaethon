package mesh

import (
	"net"
	"testing"
)

// TestPartialSyncFrameKeepsNodeAddress：增量对账的 push/pull 帧只带部分 LSA，
// 绝不能影响 nodeID → subnet / EIP / 拓扑视图的解析结果——这些只由 LSDB 决定。
func TestPartialSyncFrameKeepsNodeAddress(t *testing.T) {
	m := NewMeshManager("self", net.ParseIP("192.0.2.1"), nil,
		mustCIDR(t, "192.0.2.0/28"), "192.0.2.0/28", nil, nil,
		mustCIDR(t, "192.0.2.0/24"), 28)
	s := &bundleSender{nodeID: "peerA"}
	m.topology.RegisterPeer(s)

	full := GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{
		{NodeID: "peerA", Subnet: "192.0.2.16/28", Version: 1, Hop: 0},
		{NodeID: "peerB", Subnet: "192.0.2.32/28", Version: 1, Hop: 1},
	}}
	if ok, _ := m.topology.UpdateGossip(s, full); !ok {
		t.Fatal("full announcement rejected")
	}
	if got := m.GetEIPForNode("peerA"); got == nil || got.String() != "192.0.2.20" {
		t.Fatalf("peerA EIP = %v, want 192.0.2.20", got)
	}

	// 部分对账帧：没有发送方自己的 Hop=0 宣告，只有一条中继 claim。
	partial := GossipInfo{ClaimedSubnets: []GossipClaimedSubnet{
		{NodeID: "peerC", Subnet: "192.0.2.48/28", Version: 1, Hop: 1},
	}}
	if _, accepted := m.topology.UpdateGossip(s, partial); !accepted {
		t.Fatal("partial frame LSA not accepted")
	}

	if got := m.GetEIPForNode("peerA"); got == nil || got.String() != "192.0.2.20" {
		t.Fatalf("peerA EIP after partial frame = %v, want 192.0.2.20", got)
	}
	if got := m.GetEIPForNode("peerB"); got == nil || got.String() != "192.0.2.36" {
		t.Fatalf("peerB EIP after partial frame = %v, want 192.0.2.36", got)
	}
	if got := m.GetVIPForNode("peerB"); got == nil || got.String() != "192.0.2.33" {
		t.Fatalf("peerB VIP after partial frame = %v, want 192.0.2.33", got)
	}

	topo := m.GetTopology()
	peers := topo["peers"].([]map[string]interface{})
	if len(peers) != 1 || peers[0]["subnet"] != "192.0.2.16/28" {
		t.Fatalf("topology peer subnet = %+v, want 192.0.2.16/28", peers)
	}
}
