package p2p

import (
	"testing"
	"time"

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

// 被动 leg 构造时预算为 0（无本地代理配置），收到对端声明后通过
// SetPeerDeclaredMTU 镜像为无向链路预算。镜像语义是"当前快照"而非粘性最小值：
// 上调、下调、清除（对端撤回声明）都即时生效。
func TestUDPLegInheritsDeclaredMTU(t *testing.T) {
	tr := newUDPLegTransport(&stubLegTransport{}, false, "", nil, 0)
	defer tr.Close()

	if got := tr.maxDgramBudget(); got != legFragmentLimit {
		t.Fatalf("undeclared budget = %d, want %d", got, legFragmentLimit)
	}

	tr.SetPeerDeclaredMTU(1280)
	if got := tr.maxDgramBudget(); got != 1252 {
		t.Fatalf("inherited budget = %d, want 1252 (1280-28)", got)
	}

	// 镜像可上调：对端后来声明更宽（如纠正误配）应即时放宽。
	tr.SetPeerDeclaredMTU(1400)
	if got := tr.maxDgramBudget(); got != 1372 {
		t.Fatalf("raised budget = %d, want 1372 (1400-28)", got)
	}

	// 对端撤回声明（0）必须清除继承值，不能永久锁死旧值。
	tr.SetPeerDeclaredMTU(0)
	if got := tr.maxDgramBudget(); got != legFragmentLimit {
		t.Fatalf("cleared budget = %d, want %d (undeclared)", got, legFragmentLimit)
	}
}

// 主动侧的声明以本地配置为权威：它跟踪实时配置源（可升可降可清），
// 且忽略对端 gossip 的镜像值，避免"对端不声明"把本地声明清零。
func TestUDPLegActiveUsesLiveDeclSource(t *testing.T) {
	var decl uint16 = 1400
	tr := newUDPLegTransport(&stubLegTransport{}, true, "", nil, 1400)
	defer tr.Close()

	tr.SetDeclaredMTUSource(func() uint16 { return decl })
	tr.tickProber(time.Now())
	if got := tr.maxDgramBudget(); got != 1372 {
		t.Fatalf("active budget = %d, want 1372 (1400-28)", got)
	}

	decl = 1280
	tr.tickProber(time.Now())
	if got := tr.maxDgramBudget(); got != 1252 {
		t.Fatalf("lowered live budget = %d, want 1252", got)
	}

	decl = 1400
	tr.tickProber(time.Now())
	if got := tr.maxDgramBudget(); got != 1372 {
		t.Fatalf("raised live budget = %d, want 1372", got)
	}

	decl = 0
	tr.tickProber(time.Now())
	if got := tr.maxDgramBudget(); got != legFragmentLimit {
		t.Fatalf("cleared live budget = %d, want %d", got, legFragmentLimit)
	}

	// 对端 gossip 镜像不得改写主动侧的权威声明。
	decl = 1280
	tr.tickProber(time.Now())
	tr.SetPeerDeclaredMTU(900)
	if got := tr.maxDgramBudget(); got != 1252 {
		t.Fatalf("peer mirror clobbered active budget = %d, want 1252", got)
	}
}
