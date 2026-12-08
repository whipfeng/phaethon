package mesh

import (
	"encoding/json"
	"testing"
	"time"
)

// G3 修订回归：质量以量化 Dijkstra 成本回 LSA（OSPF metric 语义）。
// 原始丢包率/延迟不再洪泛；量化 + 15% 迟滞保证噪声不 bump 版本。

func TestQuantizeLinkCost(t *testing.T) {
	cases := []struct {
		in   float64
		want uint32
	}{
		{1, 1},
		{12, 12},
		{99, 99},
		{137, 140},
		{1000, 1000},
		{3382, 3400},
		{4198, 4200},
	}
	for _, tc := range cases {
		if got := quantizeLinkCost(tc.in); got != tc.want {
			t.Errorf("quantizeLinkCost(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
	if got := quantizeLinkCost(0); got != 0 {
		t.Errorf("quantizeLinkCost(0) = %d, want 0", got)
	}
}

func TestAdvertisedCostHysteresis(t *testing.T) {
	q := NewPeerQuality()
	// 首次测量直接采纳
	if got := q.AdvertisedCost(100, true); got != 100 {
		t.Fatalf("first advertise = %d, want 100", got)
	}
	// 10% 噪声 < 15% 迟滞带 → 保持已宣告值（LSA 内容稳定）
	if got := q.AdvertisedCost(110, true); got != 100 {
		t.Fatalf("10%% noise = %d, want held 100", got)
	}
	// 40% 跨带 → 重宣告
	if got := q.AdvertisedCost(140, true); got != 140 {
		t.Fatalf("40%% move = %d, want 140", got)
	}
	// 5% 噪声 → 保持
	if got := q.AdvertisedCost(147, true); got != 140 {
		t.Fatalf("5%% noise = %d, want held 140", got)
	}
	// 大幅劣化 → 跟随
	if got := q.AdvertisedCost(4000, true); got != 4000 {
		t.Fatalf("degrade = %d, want 4000", got)
	}
	// 质量数据消失 → 收敛 0（消费端应用无数据基线）
	if got := q.AdvertisedCost(4000, false); got != 0 {
		t.Fatalf("no-data = %d, want 0", got)
	}
	// 数据恢复 → 重新采纳
	if got := q.AdvertisedCost(150, true); got != 150 {
		t.Fatalf("recover = %d, want 150", got)
	}
}

// 成本档位变化必须被 lsaContentEqual 视为内容变化 → LSA 版本 bump → 全网重洪泛。
func TestCostChangeBumpsLSAVersion(t *testing.T) {
	m := g1Manager(t)
	sender := &linkTestSender{nodeID: "peer", proxy: "peer-link", localSeq: 1, remoteQ: 2}
	peers := []*PeerInfo{{Sender: sender}}

	m.qualityTracker.Get("peer", 1).UpdateACKStats(100*time.Millisecond, 0, 0, 20)

	own1 := m.buildOwnLSA(peers, nil, nil)
	if len(own1.Neighbors) != 1 || own1.Neighbors[0].Links[0].Cost != 100 {
		t.Fatalf("own LSA cost = %+v, want 100", own1.Neighbors)
	}
	v1 := m.resolveOwnLSAVersion(&own1)

	// 10% 噪声：量化后 110，迟滞保持 100 → 内容不变 → 版本复用
	m.qualityTracker.Get("peer", 1).UpdateACKStats(110*time.Millisecond, 0, 0, 20)
	own1b := m.buildOwnLSA(peers, nil, nil)
	if got := m.resolveOwnLSAVersion(&own1b); got != v1 {
		t.Fatalf("noise bump version to %d, want reuse %d", got, v1)
	}

	// 5 倍劣化：跨越迟滞带 → 内容变化 → 版本 bump
	m.qualityTracker.Get("peer", 1).UpdateACKStats(500*time.Millisecond, 0, 0, 20)
	own2 := m.buildOwnLSA(peers, nil, nil)
	if own2.Neighbors[0].Links[0].Cost != 500 {
		t.Fatalf("degraded cost = %d, want 500", own2.Neighbors[0].Links[0].Cost)
	}
	v2 := m.resolveOwnLSAVersion(&own2)
	if v2 <= v1 {
		t.Fatalf("cost change must bump version: %d -> %d", v1, v2)
	}
	if claimContentEqual(m.lastOwnLSA, &own1) {
		t.Fatal("cost change must be seen as content change")
	}
}

// 消费端三态：量化 Cost 优先；旧节点原始 SRTT 回退；都缺省 → 1000 基线。
func TestTopologyGraphConsumesCost(t *testing.T) {
	m := &MeshManager{nodeID: "self", topology: NewTopology("self")}
	mkLSA := func(links []GossipLink) *NodeLSA {
		return &NodeLSA{Type: LSATypeTopology, Origin: "A", Neighbors: []GossipNeighbor{{NodeID: "B", Links: links}}}
	}

	g := m.buildTopologyGraph(nil, []*NodeLSA{mkLSA([]GossipLink{{Cost: 3400}})})
	if got := g.Edges["A"]["B"][0].Cost; got != 3400 {
		t.Fatalf("quantized cost = %v, want 3400", got)
	}

	g = m.buildTopologyGraph(nil, []*NodeLSA{mkLSA([]GossipLink{{SRTT: 100, LossRate: 0.2}})})
	want := linkCost(100, 0.2, 0, 0, 0, 1.0)
	if got := g.Edges["A"]["B"][0].Cost; got != want {
		t.Fatalf("legacy srtt cost = %v, want %v", got, want)
	}

	g = m.buildTopologyGraph(nil, []*NodeLSA{mkLSA([]GossipLink{{}})})
	if got := g.Edges["A"]["B"][0].Cost; got != 1000 {
		t.Fatalf("no-data cost = %v, want 1000", got)
	}
}

// wire 往返：cost 字段随 JSON 序列化保留（老节点忽略未知字段）。
func TestGossipLinkCostWireRoundTrip(t *testing.T) {
	data, err := json.Marshal(GossipLink{LocalSeq: 3, RemoteSeq: 4, Cost: 3400})
	if err != nil {
		t.Fatal(err)
	}
	var back GossipLink
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.Cost != 3400 || back.LocalSeq != 3 {
		t.Fatalf("roundtrip = %+v", back)
	}
}
