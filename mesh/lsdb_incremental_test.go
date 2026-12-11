package mesh

import "testing"

// TestChangedSinceTracksWatermark：增量洪泛的变更水位——只有新入表或更新的
// LSA 出现在水位之后；同版本重发/更旧版本不推进水位。
func TestChangedSinceTracksWatermark(t *testing.T) {
	topo := NewTopology("self")

	topo.mu.Lock()
	ok, _ := topo.upsertLSALocked(&NodeLSA{
		Type: LSATypeTopology, Origin: "nodeA", Version: 1, Subnet: "192.0.2.0/24",
	})
	topo.mu.Unlock()
	if !ok {
		t.Fatal("initial LSA not accepted")
	}

	changed, rev1 := topo.ChangedSince(0)
	if len(changed) != 1 || changed[0].Origin != "nodeA" || rev1 == 0 {
		t.Fatalf("initial delta = %+v rev=%d", changed, rev1)
	}

	// 同版本重发：不入表、不推进水位。
	topo.mu.Lock()
	ok, _ = topo.upsertLSALocked(&NodeLSA{
		Type: LSATypeTopology, Origin: "nodeA", Version: 1, Subnet: "192.0.2.0/24",
	})
	topo.mu.Unlock()
	if ok {
		t.Fatal("same-version LSA must be rejected")
	}
	if changed, rev := topo.ChangedSince(rev1); len(changed) != 0 || rev != rev1 {
		t.Fatalf("same-version re-send advanced watermark: delta=%+v rev=%d (want %d)", changed, rev, rev1)
	}

	// 新版本：出现在旧水位之后，且只出现一次。
	topo.mu.Lock()
	ok, _ = topo.upsertLSALocked(&NodeLSA{
		Type: LSATypeTopology, Origin: "nodeA", Version: 2, Subnet: "192.0.2.0/24",
	})
	topo.mu.Unlock()
	if !ok {
		t.Fatal("newer LSA not accepted")
	}
	changed, rev2 := topo.ChangedSince(rev1)
	if len(changed) != 1 || changed[0].Version != 2 || rev2 <= rev1 {
		t.Fatalf("delta after update = %+v rev=%d", changed, rev2)
	}
	if changed, rev := topo.ChangedSince(rev2); len(changed) != 0 || rev != rev2 {
		t.Fatalf("watermark advanced again: delta=%+v rev=%d", changed, rev)
	}
}

type incrementalCapSender struct {
	*fakePeerSender
	incremental bool
}

func (s *incrementalCapSender) SupportsGossipIncremental() bool { return s.incremental }

// TestPeerSupportsGossipIncremental：只有显式声明 gossip-incremental-v1 的
// 对端才收增量洪泛；老 build（无该能力集）继续收全量。
func TestPeerSupportsGossipIncremental(t *testing.T) {
	if peerSupportsGossipIncremental(&fakePeerSender{}) {
		t.Fatal("legacy sender must not be treated as incremental")
	}
	if !peerSupportsGossipIncremental(&incrementalCapSender{incremental: true}) {
		t.Fatal("declared incremental capability must be honoured")
	}
	if peerSupportsGossipIncremental(&incrementalCapSender{incremental: false}) {
		t.Fatal("undeclared incremental capability must stay full-flood")
	}
}
