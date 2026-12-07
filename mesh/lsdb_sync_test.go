package mesh

import (
	"encoding/json"
	"testing"
	"time"
)

// TestTypedLSACoexistAndAging：同一 origin 的拓扑与名单 LSA 在统一 LSDB 中
// 互不覆盖；TTL 老化只作用于拓扑类型，名单不老化（显式吊销 + epoch，设计 §7）。
func TestTypedLSACoexistAndAging(t *testing.T) {
	topo := NewTopology("self")

	topo.mu.Lock()
	ok, _ := topo.upsertLSALocked(&NodeLSA{
		Type: LSATypeTopology, Origin: "nodeX", Version: 100, Subnet: "203.0.113.0/16",
	})
	if !ok {
		topo.mu.Unlock()
		t.Fatal("topology LSA not accepted")
	}
	ok, _ = topo.upsertLSALocked(&NodeLSA{
		Type: LSATypeRoster, Origin: RosterOrigin, Version: 5,
		Roster: &RosterLSA{Epoch: 5, Entries: []RosterEntry{{NodeID: "nodeX", Fingerprint: "aa"}}},
	})
	if !ok {
		topo.mu.Unlock()
		t.Fatal("roster LSA not accepted")
	}
	topo.mu.Unlock()

	if topo.GetLSA("nodeX") == nil {
		t.Fatal("topology LSA missing")
	}
	if topo.GetRoster() == nil || topo.GetRoster().Roster.Epoch != 5 {
		t.Fatal("roster LSA missing")
	}

	// 负 TTL：拓扑被老化并记录 floor；名单必须幸存。
	if !topo.pruneStaleLSAs(-time.Second) {
		t.Fatal("prune should report change")
	}
	if topo.GetLSA("nodeX") != nil {
		t.Fatal("stale topology LSA should be pruned")
	}
	if topo.GetRoster() == nil {
		t.Fatal("roster must not age out (无 TTL，显式吊销)")
	}

	// 老化后的 floor 防复活：旧版本拓扑 LSA 不再被接受。
	topo.mu.Lock()
	ok, _ = topo.upsertLSALocked(&NodeLSA{Type: LSATypeTopology, Origin: "nodeX", Version: 100})
	topo.mu.Unlock()
	if ok {
		t.Fatal("pruned version must be below floor (防复活)")
	}
}

// TestSyncDiffBothDirections：摘要对账双向增量（设计 §7 DBD 语义）。
func TestSyncDiffBothDirections(t *testing.T) {
	topo := NewTopology("self")
	topo.mu.Lock()
	topo.upsertLSALocked(&NodeLSA{Type: LSATypeTopology, Origin: "nodeB", Version: 10})
	topo.upsertLSALocked(&NodeLSA{Type: LSATypeTopology, Origin: "nodeC", Version: 5})
	topo.mu.Unlock()

	peerDigests := []LSADigest{
		{Type: LSATypeTopology, Origin: "nodeB", Version: 9},  // 本端更新 → push
		{Type: LSATypeTopology, Origin: "nodeC", Version: 6},  // 对端更新 → want
		{Type: LSATypeTopology, Origin: "nodeD", Version: 3},  // 本端缺失 → want
		{Type: LSATypeTopology, Origin: "self", Version: 999}, // 自身权威 → 忽略
		{Type: LSATypeRoster, Origin: RosterOrigin, Version: 7}, // 本端缺失 → want
	}
	push, want := topo.SyncDiff(peerDigests, "self")

	pushOrigins := map[string]bool{}
	for _, l := range push {
		pushOrigins[l.Origin] = true
	}
	if !pushOrigins["nodeB"] || len(push) != 1 {
		t.Fatalf("push = %v, want only nodeB", pushOrigins)
	}
	wantKeys := map[lsaKey]bool{}
	for _, d := range want {
		wantKeys[lsaKey{typ: d.Type, origin: d.Origin}] = true
	}
	if !wantKeys[lsaKey{typ: LSATypeTopology, origin: "nodeC"}] ||
		!wantKeys[lsaKey{typ: LSATypeTopology, origin: "nodeD"}] ||
		!wantKeys[lsaKey{typ: LSATypeRoster, origin: RosterOrigin}] ||
		len(want) != 3 {
		t.Fatalf("want = %v", want)
	}
	// 对端缺失 nodeB（digests 无该条目）也应触发 push。
	push2, _ := topo.SyncDiff(nil, "self")
	if len(push2) != 2 { // nodeB + nodeC
		t.Fatalf("empty digest push = %d entries, want 2", len(push2))
	}
}

// TestDigestWireRoundTrip：Digests 挂在 GossipInfo 上经 JSON 往返无损，
// 旧节点忽略未知字段（混跑兼容）。
func TestDigestWireRoundTrip(t *testing.T) {
	info := GossipInfo{
		Cmd: "gossip",
		ClaimedSubnets: []GossipClaimedSubnet{{
			Subnet: "203.0.113.0/16", NodeID: "nodeB", Version: 10, Hop: 1,
		}},
		Digests: []LSADigest{
			{Type: LSATypeTopology, Origin: "nodeB", Version: 10},
			{Type: LSATypeRoster, Origin: RosterOrigin, Version: 5},
		},
	}
	data, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back GossipInfo
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(back.Digests) != 2 || back.Digests[1].Type != LSATypeRoster || back.Digests[1].Version != 5 {
		t.Fatalf("digests roundtrip lost: %+v", back.Digests)
	}
	if len(back.ClaimedSubnets) != 1 || back.ClaimedSubnets[0].NodeID != "nodeB" {
		t.Fatalf("claims roundtrip lost: %+v", back.ClaimedSubnets)
	}

	// 旧载荷（无 digests 字段）解析不受影响。
	old := `{"cmd":"gossip","claimedSubnets":[{"subnet":"203.0.113.0/16","nodeId":"legacy","version":3,"hop":0}]}`
	var legacy GossipInfo
	if err := json.Unmarshal([]byte(old), &legacy); err != nil || len(legacy.ClaimedSubnets) != 1 {
		t.Fatalf("legacy payload parse: %v %+v", err, legacy)
	}
}

// TestRosterFloorMonotonic：名单 epoch 同样受 floor 保护，旧名单不能复活
// （防重放旧名单，设计 §8）。
func TestRosterFloorMonotonic(t *testing.T) {
	topo := NewTopology("self")
	topo.mu.Lock()
	topo.upsertLSALocked(&NodeLSA{Type: LSATypeRoster, Origin: RosterOrigin, Version: 9,
		Roster: &RosterLSA{Epoch: 9}})
	topo.lsaFloor[lsaKey{typ: LSATypeRoster, origin: RosterOrigin}] = 9
	ok, _ := topo.upsertLSALocked(&NodeLSA{Type: LSATypeRoster, Origin: RosterOrigin, Version: 9,
		Roster: &RosterLSA{Epoch: 9}})
	topo.mu.Unlock()
	if ok {
		t.Fatal("replayed roster epoch must be rejected by floor")
	}
}

type gossipCaptureSender struct {
	linkTestSender
	gossip [][]byte
}

func (s *gossipCaptureSender) SendGossip(data []byte) {
	s.gossip = append(s.gossip, data)
}

func TestIncrementalGossipCarriesProtocolVersion(t *testing.T) {
	m := &MeshManager{nodeID: "self", topology: NewTopology("self")}
	m.topology.mu.Lock()
	m.topology.upsertLSALocked(&NodeLSA{Type: LSATypeTopology, Origin: "nodeB", Version: 10})
	m.topology.mu.Unlock()
	sender := &gossipCaptureSender{linkTestSender: linkTestSender{nodeID: "peer"}}

	assertProtocol := func(name string) {
		t.Helper()
		if len(sender.gossip) != 1 {
			t.Fatalf("%s sent %d gossip frames, want 1", name, len(sender.gossip))
		}
		var info GossipInfo
		if err := json.Unmarshal(sender.gossip[0], &info); err != nil {
			t.Fatalf("%s frame decode: %v", name, err)
		}
		if info.ProtocolVersion != P2PProtocolVersion || info.MinProtocolVersion != P2PProtocolVersionMin {
			t.Fatalf("%s protocol = %d/%d, want %d/%d", name,
				info.ProtocolVersion, info.MinProtocolVersion, P2PProtocolVersion, P2PProtocolVersionMin)
		}
		sender.gossip = nil
	}

	m.handleDigestSync(sender, []LSADigest{{Type: LSATypeTopology, Origin: "nodeB", Version: 9}})
	assertProtocol("digest push")

	m.HandleGossipPull(sender, []LSADigest{{Type: LSATypeTopology, Origin: "nodeB", Version: 10}})
	assertProtocol("pull response")
}
