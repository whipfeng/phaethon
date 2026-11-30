package p2p

import (
	"testing"

	"phaethon/mesh"
)

// 被动端的 leg 预算来自对端（主动侧）自己 LSA 里对这条链路的声明：只认 hop 0
// 的自身 LSA、只匹配指向本节点的邻居边，多条同名链取最小非零值。
func TestPeerDeclaredLinkMTU(t *testing.T) {
	info := mesh.GossipInfo{
		ClaimedSubnets: []mesh.GossipClaimedSubnet{
			{
				NodeID: "mb",
				Hop:    0,
				Neighbors: []mesh.GossipNeighbor{
					{NodeID: "qg", Links: []mesh.GossipLink{{LegMTU: 1400}, {LegMTU: 1280}}},
					{NodeID: "vm", Links: []mesh.GossipLink{{LegMTU: 1400}}},
				},
			},
			{
				// 转发来的第三方 LSA 不得作为本链路预算来源。
				NodeID: "other",
				Hop:    1,
				Neighbors: []mesh.GossipNeighbor{
					{NodeID: "qg", Links: []mesh.GossipLink{{LegMTU: 1300}}},
				},
			},
		},
	}

	if got := peerDeclaredLinkMTU(info, "qg"); got != 1280 {
		t.Fatalf("peerDeclaredLinkMTU(qg) = %d, want 1280 (min nonzero of hop-0 links)", got)
	}
	if got := peerDeclaredLinkMTU(info, "nobody"); got != 0 {
		t.Fatalf("peerDeclaredLinkMTU(nobody) = %d, want 0", got)
	}
	if got := peerDeclaredLinkMTU(info, ""); got != 0 {
		t.Fatalf("peerDeclaredLinkMTU(empty) = %d, want 0", got)
	}
}

// 被动 leg 构造时预算为 0（无本地代理配置），收到对端声明后通过 SetDeclaredMTU
// 继承为无向链路预算；0 不得覆盖已知声明。
func TestUDPLegInheritsDeclaredMTU(t *testing.T) {
	tr := newUDPLegTransport(&stubLegTransport{}, false, "", nil, 0)
	defer tr.Close()

	if got := tr.maxDgramBudget(); got != legFragmentLimit {
		t.Fatalf("undeclared budget = %d, want %d", got, legFragmentLimit)
	}

	tr.SetDeclaredMTU(1280)
	if got := tr.maxDgramBudget(); got != 1252 {
		t.Fatalf("inherited budget = %d, want 1252 (1280-28)", got)
	}

	// 继承只降不升：对端报更大的值不得抬高本端更紧的预算。
	tr.SetDeclaredMTU(1400)
	if got := tr.maxDgramBudget(); got != 1252 {
		t.Fatalf("higher declaration raised budget = %d, want 1252", got)
	}

	tr.SetDeclaredMTU(0)
	if got := tr.maxDgramBudget(); got != 1252 {
		t.Fatalf("zero declaration clobbered budget = %d, want 1252", got)
	}
}

// 主动侧构造时已有本地声明（如 1400），对端报更紧的 1280 时取较小者。
func TestUDPLegDeclaredMTUTakesTighter(t *testing.T) {
	tr := newUDPLegTransport(&stubLegTransport{}, true, "", nil, 1400)
	defer tr.Close()

	if got := tr.maxDgramBudget(); got != 1372 {
		t.Fatalf("local budget = %d, want 1372 (1400-28)", got)
	}
	tr.SetDeclaredMTU(1280)
	if got := tr.maxDgramBudget(); got != 1252 {
		t.Fatalf("tightened budget = %d, want 1252", got)
	}
}
