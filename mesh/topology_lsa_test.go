package mesh

import (
	"testing"
	"time"
)

func relayGossip(origin, subnet string, version uint64, hop int) GossipInfo {
	return GossipInfo{
		ClaimedSubnets: []GossipClaimedSubnet{{
			NodeID:  origin,
			Subnet:  subnet,
			Version: version,
			Hop:     hop,
		}},
	}
}

// TestLSARelayedCopyDoesNotRefreshTTL is the partition-convergence guarantee:
// re-hearing the same version through any relay must not extend the origin's
// lifetime, so once the origin stops issuing, its LSA ages out.
func TestLSARelayedCopyDoesNotRefreshTTL(t *testing.T) {
	topo := NewTopology("self")
	sender := &linkTestSender{nodeID: "relay", proxy: "TO_RELAY", localSeq: 1, remoteQ: 2}
	topo.RegisterPeer(sender)

	info := relayGossip("origin", "100.64.0.0/16", 100, 1)
	if accepted, changed := topo.UpdateGossip(sender, info); !accepted || !changed {
		t.Fatalf("first LSA: accepted=%v changed=%v, want true/true", accepted, changed)
	}
	first := topo.GetLSA("origin")
	if first == nil {
		t.Fatal("LSA not stored")
	}
	seen := first.LastSeen

	time.Sleep(2 * time.Millisecond)
	if accepted, changed := topo.UpdateGossip(sender, info); accepted || changed {
		t.Fatalf("same-version relay: accepted=%v changed=%v, want false/false", accepted, changed)
	}
	if got := topo.GetLSA("origin").LastSeen; !got.Equal(seen) {
		t.Fatalf("relayed duplicate refreshed LastSeen (%v -> %v)", seen, got)
	}
}

// TestLSAPruneAdvancesFloor: pruning an origin forgets it and rejects the old
// version forever, so an island still echoing the dead version cannot
// resurrect it; only a version above the floor (a restarted/live origin) is
// accepted.
func TestLSAPruneAdvancesFloor(t *testing.T) {
	topo := NewTopology("self")
	sender := &linkTestSender{nodeID: "relay", proxy: "TO_RELAY", localSeq: 1, remoteQ: 2}
	topo.RegisterPeer(sender)

	info := relayGossip("origin", "100.64.0.0/16", 100, 1)
	topo.UpdateGossip(sender, info)

	// Negative maxAge makes every stored entry stale regardless of wall clock.
	if !topo.pruneStaleLSAs(-time.Second) {
		t.Fatal("prune did not report a change")
	}
	if topo.GetLSA("origin") != nil {
		t.Fatal("stale LSA survived prune")
	}

	if accepted, _ := topo.UpdateGossip(sender, info); accepted {
		t.Fatal("pruned version was resurrected")
	}

	fresh := relayGossip("origin", "100.64.0.0/16", 101, 1)
	if accepted, changed := topo.UpdateGossip(sender, fresh); !accepted || !changed {
		t.Fatalf("newer version after prune: accepted=%v changed=%v, want true/true", accepted, changed)
	}
}

// TestLSAOriginReissueRefreshes: a newer version (only the origin issues one)
// is accepted and refreshes LastSeen.
func TestLSAOriginReissueRefreshes(t *testing.T) {
	topo := NewTopology("self")
	sender := &linkTestSender{nodeID: "neighbor", proxy: "TO_NEIGHBOR", localSeq: 3, remoteQ: 4}
	topo.RegisterPeer(sender)

	v1 := relayGossip("neighbor", "100.72.0.0/16", 10, 0)
	topo.UpdateGossip(sender, v1)
	seen := topo.GetLSA("neighbor").LastSeen

	time.Sleep(2 * time.Millisecond)
	v2 := relayGossip("neighbor", "100.72.0.0/16", 11, 0)
	if accepted, changed := topo.UpdateGossip(sender, v2); !accepted || changed {
		t.Fatalf("reissue with same content: accepted=%v changed=%v, want true/false", accepted, changed)
	}
	if got := topo.GetLSA("neighbor").LastSeen; !got.After(seen) {
		t.Fatalf("reissue did not refresh LastSeen (%v -> %v)", seen, got)
	}
}

// TestLSAOwnEchoIgnored: a frame echoing our own LSA must never be stored,
// otherwise a peer could shadow our authoritative advertisement.
func TestLSAOwnEchoIgnored(t *testing.T) {
	topo := NewTopology("self")
	sender := &linkTestSender{nodeID: "relay", proxy: "TO_RELAY", localSeq: 1, remoteQ: 2}
	topo.RegisterPeer(sender)

	topo.UpdateGossip(sender, relayGossip("self", "100.73.0.0/16", 99, 1))
	if topo.GetLSA("self") != nil {
		t.Fatal("own echoed LSA was stored")
	}
}
