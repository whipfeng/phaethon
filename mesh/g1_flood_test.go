package mesh

import (
	"testing"
	"time"

	"phaethon/db"
)

// G1 单测：内容驱动版本 + TTL 解耦（docs/plans/mesh-gossip-flooding-v2-design.md §4.1/§4.6）。

func g1Manager(t *testing.T) *MeshManager {
	t.Helper()
	if err := db.Init(t.TempDir() + "/g1-test.db"); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return newConsoleTestManager(t, "self", "100.0.0.0/16")
}

func g1Claim(subnet string) GossipClaimedSubnet {
	return GossipClaimedSubnet{Subnet: subnet, NodeID: "self", Hop: 0}
}

// TestResolveOwnLSAVersionContentDriven：内容未变复用版本号（不 bump）；
// 内容变化立即 bump；周期刷新到期后未变也 bump（OSPF refresh 语义）。
func TestResolveOwnLSAVersionContentDriven(t *testing.T) {
	m := g1Manager(t)

	first := g1Claim("203.0.113.0/16")
	v1 := m.resolveOwnLSAVersion(&first)
	if v1 == 0 {
		t.Fatal("first issue must bump")
	}

	// 内容未变且未到刷新周期 → 复用版本号（不写库）。
	same := g1Claim("203.0.113.0/16")
	if got := m.resolveOwnLSAVersion(&same); got != v1 {
		t.Fatalf("unchanged content reused version %d, want %d", got, v1)
	}

	// 内容变化 → 立即 bump。
	changed := g1Claim("203.0.114.0/16")
	v2 := m.resolveOwnLSAVersion(&changed)
	if v2 <= v1 {
		t.Fatalf("content change must bump: %d -> %d", v1, v2)
	}

	// 强制刷新到期（把 lastBumpAt 回拨）→ 内容未变也 bump。
	m.ownLSAMu.Lock()
	m.lastBumpAt = time.Now().Add(-m.refreshInterval() - time.Second)
	m.ownLSAMu.Unlock()
	same2 := g1Claim("203.0.114.0/16")
	v3 := m.resolveOwnLSAVersion(&same2)
	if v3 <= v2 {
		t.Fatalf("refresh due must bump even unchanged: %d -> %d", v2, v3)
	}

	// 刷新后内容未变 → 复用新版本。
	same3 := g1Claim("203.0.114.0/16")
	if got := m.resolveOwnLSAVersion(&same3); got != v3 {
		t.Fatalf("post-refresh unchanged must reuse %d, got %d", v3, got)
	}
}

// TestUpsertRejectsSameVersionRefresh：中继重发的同版本副本绝不刷新 LastSeen
// （反重写不变量——消失 origin 不可被中继复活）。
func TestUpsertRejectsSameVersionRefresh(t *testing.T) {
	neighbors := func(srtt float64) []GossipNeighbor {
		return []GossipNeighbor{{NodeID: "nodeY", Links: []GossipLink{{LocalSeq: 1, RemoteSeq: 2, SRTT: srtt}}}}
	}
	topo := NewTopology("self")
	topo.mu.Lock()
	ok, _ := topo.upsertLSALocked(&NodeLSA{Type: LSATypeTopology, Origin: "nodeX", Version: 5, Subnet: "203.0.113.0/16", Neighbors: neighbors(10)})
	topo.mu.Unlock()
	if !ok {
		t.Fatal("initial upsert failed")
	}
	stored := topo.GetLSA("nodeX")
	first := stored.LastSeen

	time.Sleep(5 * time.Millisecond)
	topo.mu.Lock()
	topo.upsertLSALocked(&NodeLSA{Type: LSATypeTopology, Origin: "nodeX", Version: 5, Subnet: "203.0.113.0/16", Neighbors: neighbors(99)})
	topo.mu.Unlock()
	stored = topo.GetLSA("nodeX")
	if !stored.LastSeen.Equal(first) {
		t.Fatal("same-version replay must not refresh LastSeen（中继不可复活 origin）")
	}
	if got := stored.Neighbors[0].Links[0].SRTT; got != 10 {
		t.Fatalf("same-version replay replaced display quality: %v", got)
	}

	topo.mu.Lock()
	ok, changed := topo.upsertLSALocked(&NodeLSA{Type: LSATypeTopology, Origin: "nodeX", Version: 6, Subnet: "203.0.113.0/16", Neighbors: neighbors(20)})
	topo.mu.Unlock()
	if !ok || changed {
		t.Fatalf("display-only refresh accepted=%v contentChanged=%v, want true/false", ok, changed)
	}
	stored = topo.GetLSA("nodeX")
	if !stored.LastSeen.After(first) {
		t.Fatal("newer version must refresh LastSeen")
	}
	if got := stored.Neighbors[0].Links[0].SRTT; got != 20 {
		t.Fatalf("new-version display quality = %v, want 20", got)
	}
}

// TestLSATTLLinkedToInterval：TTL = max(45s, 4×interval)，刷新周期 = TTL/3
// （保证 origin 刷新在老化前到达，OSPF refresh < MaxAge；4× 留 1× 余量给
// 3 跳传播链——2026-12-07 deskll/deskzq 振荡实锤后的修正）。
func TestLSATTLLinkedToInterval(t *testing.T) {
	m := g1Manager(t)
	m.SetGossipInterval(60)
	if got := m.lsaTTL(); got != 240*time.Second {
		t.Fatalf("ttl = %v, want 240s", got)
	}
	if got := m.refreshInterval(); got != 80*time.Second {
		t.Fatalf("refresh = %v, want 80s", got)
	}
	m.SetGossipInterval(10) // 低于下限钳制到 15
	if got := m.lsaTTL(); got != 60*time.Second {
		t.Fatalf("ttl floor = %v, want 60s (4×15)", got)
	}
}
