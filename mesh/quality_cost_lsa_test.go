package mesh

import (
	"encoding/json"
	"testing"
	"time"
)

// G3 修订回归：Cost 是唯一选路质量输入；量化 SRTT/loss 仅作展示快照，
// 随既有版本发布，原始采样变化不得独立 bump 版本或改变同版本内容。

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
	if got := own1.Neighbors[0].Links[0].SRTT; got != 100 {
		t.Fatalf("initial display SRTT = %v, want 100", got)
	}

	// 10% 噪声：量化后 110，迟滞保持 100 → 内容不变 → 版本复用
	m.qualityTracker.Get("peer", 1).UpdateACKStats(110*time.Millisecond, 0, 0, 20)
	own1b := m.buildOwnLSA(peers, nil, nil)
	if got := m.resolveOwnLSAVersion(&own1b); got != v1 {
		t.Fatalf("noise bump version to %d, want reuse %d", got, v1)
	}
	if got := own1b.Neighbors[0].Links[0].SRTT; got != 100 {
		t.Fatalf("same-version display SRTT mutated to %v, want previous 100", got)
	}

	// 5 倍劣化：让 100ms 基线滑出 10 分钟 RTT floor 窗口（排队噪声不改变
	// 基线，只有持续劣化才重新定价）→ 内容变化 → 版本 bump。
	q := m.qualityTracker.Get("peer", 1)
	now := time.Now()
	q.clock = func() time.Time { return now }
	for i := 0; i < rttFloorBuckets; i++ {
		now = now.Add(rttFloorBucketDur)
		q.UpdateACKStats(500*time.Millisecond, 0, 0, 20)
	}
	own2 := m.buildOwnLSA(peers, nil, nil)
	if own2.Neighbors[0].Links[0].Cost != 500 {
		t.Fatalf("degraded cost = %d, want 500", own2.Neighbors[0].Links[0].Cost)
	}
	v2 := m.resolveOwnLSAVersion(&own2)
	if got := own2.Neighbors[0].Links[0].SRTT; got != 500 {
		t.Fatalf("new-version display SRTT = %v, want 500", got)
	}
	if v2 <= v1 {
		t.Fatalf("cost change must bump version: %d -> %d", v1, v2)
	}
	if claimContentEqual(m.lastOwnLSA, &own1) {
		t.Fatal("cost change must be seen as content change")
	}
}

func TestFreshPriorNotAdvertisedAsDisplayQuality(t *testing.T) {
	m := g1Manager(t)
	sender := &linkTestSender{nodeID: "peer", proxy: "peer-link", localSeq: 1, remoteQ: 2}
	own := m.buildOwnLSA([]*PeerInfo{{Sender: sender}}, nil, nil)
	m.resolveOwnLSAVersion(&own)
	link := own.Neighbors[0].Links[0]
	if link.SRTT != 0 || link.LossRate != 0 {
		t.Fatalf("unprobed prior leaked into display quality: %+v", link)
	}
}

func TestOwnLSADisplayQualityPiggybacksVersions(t *testing.T) {
	m := g1Manager(t)
	sender := &linkTestSender{nodeID: "peer", proxy: "peer-link", localSeq: 1, remoteQ: 2}
	peers := []*PeerInfo{{Sender: sender}}
	q := m.qualityTracker.Get("peer", 1)
	q.UpdateACKStats(100*time.Millisecond, 0, 0, 20)
	first := m.buildOwnLSA(peers, nil, nil)
	v1 := m.resolveOwnLSAVersion(&first)
	firstBump := m.lastBumpAt

	q.UpdateACKStats(114*time.Millisecond, 0, 0, 20)
	same := m.buildOwnLSA(peers, nil, nil)
	if got := m.resolveOwnLSAVersion(&same); got != v1 {
		t.Fatalf("raw-only change bumped version: %d -> %d", v1, got)
	}
	link := same.Neighbors[0].Links[0]
	if link.SRTT != 100 || link.LossRate != 0 {
		t.Fatalf("same-version display mutated: %+v", link)
	}
	if !m.lastBumpAt.Equal(firstBump) {
		t.Fatal("same-version retransmission moved lastBumpAt")
	}

	m.ownLSAMu.Lock()
	m.lastBumpAt = time.Now().Add(-m.refreshInterval() - time.Second)
	m.ownLSAMu.Unlock()
	refreshed := m.buildOwnLSA(peers, nil, nil)
	v2 := m.resolveOwnLSAVersion(&refreshed)
	if v2 <= v1 {
		t.Fatalf("refresh did not bump: %d -> %d", v1, v2)
	}
	link = refreshed.Neighbors[0].Links[0]
	if link.SRTT != 114 || link.LossRate != 0 {
		t.Fatalf("refresh display = %+v, want 114ms/0", link)
	}

	q.UpdateACKStats(100*time.Millisecond, 0.02, 0, 20)
	sameLoss := m.buildOwnLSA(peers, nil, nil)
	if got := m.resolveOwnLSAVersion(&sameLoss); got != v2 {
		t.Fatalf("loss-only change bumped version: %d -> %d", v2, got)
	}
	link = sameLoss.Neighbors[0].Links[0]
	if link.SRTT != 114 || link.LossRate != 0 {
		t.Fatalf("same-version loss display mutated: %+v", link)
	}

	m.ownLSAMu.Lock()
	m.lastBumpAt = time.Now().Add(-m.refreshInterval() - time.Second)
	m.ownLSAMu.Unlock()
	lossRefreshed := m.buildOwnLSA(peers, nil, nil)
	m.resolveOwnLSAVersion(&lossRefreshed)
	link = lossRefreshed.Neighbors[0].Links[0]
	if link.SRTT != 100 || link.LossRate != 0.02 {
		t.Fatalf("loss refresh display = %+v, want 100ms/0.02", link)
	}

	q.UpdateACKStats(105*time.Millisecond, 0.025, 0, 20)
	m.ownLSAMu.Lock()
	m.lastBumpAt = time.Now().Add(-m.refreshInterval() - time.Second)
	m.ownLSAMu.Unlock()
	held := m.buildOwnLSA(peers, nil, nil)
	m.resolveOwnLSAVersion(&held)
	link = held.Neighbors[0].Links[0]
	if link.SRTT != 100 || link.LossRate != 0.02 {
		t.Fatalf("display deadband did not hold: %+v", link)
	}

	q.Reset()
	m.ownLSAMu.Lock()
	m.lastBumpAt = time.Now().Add(-m.refreshInterval() - time.Second)
	m.ownLSAMu.Unlock()
	cleared := m.buildOwnLSA(peers, nil, nil)
	m.resolveOwnLSAVersion(&cleared)
	link = cleared.Neighbors[0].Links[0]
	if link.SRTT != 0 || link.LossRate != 0 {
		t.Fatalf("invalid measurement did not clear display: %+v", link)
	}
}

// 消费端三态：量化 Cost 优先；旧节点原始 SRTT 回退；都缺省 → 1000 基线。
func TestTopologyGraphConsumesCost(t *testing.T) {
	m := &MeshManager{nodeID: "self", topology: NewTopology("self")}
	mkLSA := func(links []GossipLink) *NodeLSA {
		return &NodeLSA{Type: LSATypeTopology, Origin: "A", Neighbors: []GossipNeighbor{{NodeID: "B", Links: links}}}
	}

	g := m.buildTopologyGraph(nil, []*NodeLSA{mkLSA([]GossipLink{{Cost: 3400, SRTT: 1, LossRate: 0.9}})})
	if got := g.Edges["A"]["B"][0].Cost; got != 3400 {
		t.Fatalf("quantized cost = %v, want 3400", got)
	}

	g = m.buildTopologyGraph(nil, []*NodeLSA{mkLSA([]GossipLink{{SRTT: 100, LossRate: 0.2}})})
	want := linkCost(100, 0.2, 0, 0, 1.0)
	if got := g.Edges["A"]["B"][0].Cost; got != want {
		t.Fatalf("legacy srtt cost = %v, want %v", got, want)
	}

	g = m.buildTopologyGraph(nil, []*NodeLSA{mkLSA([]GossipLink{{}})})
	if got := g.Edges["A"]["B"][0].Cost; got != 1000 {
		t.Fatalf("no-data cost = %v, want 1000", got)
	}
}

// wire 往返：Cost 与展示快照均随 JSON 保留（老节点忽略未知 Cost）。
func TestGossipLinkCostWireRoundTrip(t *testing.T) {
	data, err := json.Marshal(GossipLink{LocalSeq: 3, RemoteSeq: 4, Cost: 3400, SRTT: 25, LossRate: 0.02})
	if err != nil {
		t.Fatal(err)
	}
	var back GossipLink
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.Cost != 3400 || back.LocalSeq != 3 || back.SRTT != 25 || back.LossRate != 0.02 {
		t.Fatalf("roundtrip = %+v", back)
	}
}

func TestFullTopologyOmitsMissingDisplayQuality(t *testing.T) {
	data, err := json.Marshal(FullTopologyLink{Cost: 100})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]interface{}
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["srtt"]; ok {
		t.Fatal("missing SRTT must be omitted, not serialized as zero")
	}
	if _, ok := fields["lossRate"]; ok {
		t.Fatal("missing lossRate must be omitted, not serialized as zero")
	}
	if fields["cost"] != float64(100) {
		t.Fatalf("cost = %v, want 100", fields["cost"])
	}
}
