package mesh

import (
	"bytes"
	"fmt"
	"testing"
)

// v4Claim adds a capacity measurement to the shared v3 fixture.
func v4Claim(nodeID string, version uint64, subnet string, capBps uint64) GossipClaimedSubnet {
	c := v3Claim(nodeID, version, subnet)
	c.Neighbors[0].Links[0].CapacityBps = capBps
	return c
}

// TestCanonicalV3ProjectsCapacity: v3 stays byte-identical when capacity is
// added (old verifiers keep accepting), while v4 covers it.
func TestCanonicalV3ProjectsCapacity(t *testing.T) {
	a := v3Claim("nodeX", 5, "203.0.113.0/24")
	b := cloneClaim(a)
	b.Neighbors[0].Links[0].CapacityBps = 4_000_000
	if !bytes.Equal(CanonicalTopologyLSAV3(&a), CanonicalTopologyLSAV3(&b)) {
		t.Fatal("v3 canonical must project CapacityBps to zero")
	}
	if bytes.Equal(CanonicalTopologyLSAV4(&a), CanonicalTopologyLSAV4(&b)) {
		t.Fatal("v4 canonical must cover CapacityBps")
	}
}

// TestSignVerifyTopologyLSAV4: capacity is signed in v4; tampering, stripping
// v4, or a v3-only LSA carrying capacity must all be rejected.
func TestSignVerifyTopologyLSAV4(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	id := newTestIdentity(t, "nodeX", caKey, caDER, caPool)

	claim := v4Claim("nodeX", 9, "203.0.113.0/24", 5_000_000)
	if err := SignTopologyLSA(id.Certificate.PrivateKey, &claim); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if len(claim.SigV3) == 0 || len(claim.SignedV3) == 0 {
		t.Fatal("v3 signature must always be emitted")
	}
	if len(claim.SigV4) == 0 || len(claim.SignedV4) == 0 {
		t.Fatal("v4 signature must be emitted when capacity is present")
	}
	body, err := VerifyTopologyLSA(&claim, id.Leaf)
	if err != nil {
		t.Fatalf("verify v4: %v", err)
	}
	var got uint64
	for _, n := range body.Neighbors {
		if n.NodeID == "b" && len(n.Links) > 0 {
			got = n.Links[0].CapacityBps
		}
	}
	if got != 5_000_000 {
		t.Fatalf("signed body lost capacity: %+v", body.Neighbors)
	}

	// Wire capacity changed without re-signing → rejected.
	tampered := cloneClaim(claim)
	tampered.Neighbors[0].Links[0].CapacityBps = 50_000_000
	if _, err := VerifyTopologyLSA(&tampered, id.Leaf); err == nil {
		t.Fatal("forged capacity must fail v4 verification")
	}

	// Relay strips v4 while keeping the capacity → rejected (capacity would be
	// unauthenticated).
	stripped := cloneClaim(claim)
	stripped.SignedV4, stripped.SigV4 = nil, nil
	if _, err := VerifyTopologyLSA(&stripped, id.Leaf); err == nil {
		t.Fatal("v3-only LSA carrying capacity must be rejected")
	}

	// No capacity → no v4, and v3 verification still works.
	plain := v3Claim("nodeX", 9, "203.0.113.0/24")
	if err := SignTopologyLSA(id.Certificate.PrivateKey, &plain); err != nil {
		t.Fatal(err)
	}
	if len(plain.SigV4) != 0 || len(plain.SignedV4) != 0 {
		t.Fatal("v4 must be omitted when no capacity is advertised")
	}
	if _, err := VerifyTopologyLSA(&plain, id.Leaf); err != nil {
		t.Fatalf("verify v3 fallback: %v", err)
	}
}

// TestNormaliseUndirectedCapacity: the pair takes the slowest *measured*
// direction, and unknown (0) never narrows. ACK-only directions are reported
// as unknown by p2p, so a download pair keeps its bulk-direction value.
func TestNormaliseUndirectedCapacity(t *testing.T) {
	g := &TopologyGraph{
		Nodes: map[string]bool{"a": true, "b": true, "c": true},
		Edges: map[string]map[string][]*LinkQualityInfo{
			"a": {"b": {{From: "a", To: "b", CapacityBps: 1_000_000}}},
			"b": {"a": {{From: "b", To: "a", CapacityBps: 500_000}}, "c": {{From: "b", To: "c", CapacityBps: 2_000_000}}},
			"c": {"b": {{From: "c", To: "b"}}},
		},
	}
	g.normaliseUndirectedCapacity()
	if got := g.Edges["a"]["b"][0].CapacityBps; got != 500_000 {
		t.Fatalf("a→b capacity = %d, want 500000", got)
	}
	if got := g.Edges["b"]["a"][0].CapacityBps; got != 500_000 {
		t.Fatalf("b→a capacity = %d, want 500000", got)
	}
	if got := g.Edges["b"]["c"][0].CapacityBps; got != 2_000_000 {
		t.Fatalf("b→c capacity = %d, want 2000000", got)
	}
	if got := g.Edges["c"]["b"][0].CapacityBps; got != 2_000_000 {
		t.Fatalf("c→b capacity = %d, want inherited 2000000", got)
	}
}

// TestDijkstraBottleneckCapacity: the path carries the smallest edge capacity.
func TestDijkstraBottleneckCapacity(t *testing.T) {
	g := &TopologyGraph{
		Nodes: map[string]bool{"a": true, "b": true, "c": true},
		Edges: map[string]map[string][]*LinkQualityInfo{
			"a": {
				"b": {{From: "a", To: "b", Cost: 10, CapacityBps: 1_000_000}},
				"c": {{From: "a", To: "c", Cost: 100, CapacityBps: 900_000}},
			},
			"b": {"c": {{From: "b", To: "c", Cost: 10, CapacityBps: 200_000}}},
		},
	}
	res := dijkstra(g, "a")
	got := res["c"]
	if got.NextHop != "b" {
		t.Fatalf("next hop = %q, want b", got.NextHop)
	}
	if got.CapacityBps != 200_000 {
		t.Fatalf("path capacity = %d, want 200000 (bottleneck)", got.CapacityBps)
	}
}

func testOwnerPicker(t *testing.T, paths map[string]dijkstraResult) *MeshManager {
	t.Helper()
	m := &MeshManager{}
	m.routeTable.Store(&routeTable{bestPaths: paths})
	return m
}

// TestPickWeightedOwnerNoHardTier: a slower owner stays eligible and keeps a
// proportional minority share. Capacity is a weight, not an exclusion verdict:
// a passive delivered-rate sample is a floor, so excluding on a 2x gap turns
// measurement noise into a sustained misroute.
func TestPickWeightedOwnerNoHardTier(t *testing.T) {
	m := testOwnerPicker(t, map[string]dijkstraResult{
		"slow": {Cost: 50, CapacityBps: 100_000},
		"fast": {Cost: 50, CapacityBps: 1_000_000},
	})
	avail := []RouteEntry{{NodeID: "slow"}, {NodeID: "fast"}}
	slow := 0
	const n = 4000
	for i := 0; i < n; i++ {
		key := selectionKey{Src: "10.0.0.1", Target: fmt.Sprintf("10.1.%d.%d", i/256, i%256)}
		if m.pickWeightedOwner(key, avail) == "slow" {
			slow++
		}
	}
	if slow == 0 {
		t.Fatal("slower owner was excluded outright; capacity must only weigh")
	}
	if slow > n/2 {
		t.Fatalf("slower owner got %d/%d, want a minority share", slow, n)
	}
}

// TestPickWeightedOwnerUnknownEligible: an unmeasured owner stays eligible as
// an explorer once a measured owner exists.
func TestPickWeightedOwnerUnknownEligible(t *testing.T) {
	m := testOwnerPicker(t, map[string]dijkstraResult{
		"known":   {Cost: 50, CapacityBps: 1_000_000},
		"unknown": {Cost: 50},
	})
	avail := []RouteEntry{{NodeID: "known"}, {NodeID: "unknown"}}
	seenUnknown := false
	for i := 0; i < 500; i++ {
		key := selectionKey{Src: "10.0.0.1", Target: fmt.Sprintf("10.2.%d.%d", i/256, i%256)}
		if m.pickWeightedOwner(key, avail) == "unknown" {
			seenUnknown = true
			break
		}
	}
	if !seenUnknown {
		t.Fatal("unmeasured owner was never selected; exploration is lost")
	}
}

// TestPickWeightedOwnerProportional: within a tier, selection follows
// capacity/cost (2x capacity → ~2/3 of flows).
func TestPickWeightedOwnerProportional(t *testing.T) {
	m := testOwnerPicker(t, map[string]dijkstraResult{
		"big":   {Cost: 50, CapacityBps: 2_000_000},
		"small": {Cost: 50, CapacityBps: 1_000_000},
	})
	avail := []RouteEntry{{NodeID: "big"}, {NodeID: "small"}}
	big := 0
	const n = 3000
	for i := 0; i < n; i++ {
		key := selectionKey{Src: "10.0.0.1", Target: fmt.Sprintf("10.3.%d.%d", i/256, i%256)}
		if m.pickWeightedOwner(key, avail) == "big" {
			big++
		}
	}
	if big < n*55/100 {
		t.Fatalf("big owner selected %d/%d times, want >55%%", big, n)
	}
}

// TestPickWeightedOwnerCostTierExcludesMuchSlower: cost decides primary
// eligibility; a 2x slower owner stays standby even with 100x the capacity.
func TestPickWeightedOwnerCostTierExcludesMuchSlower(t *testing.T) {
	m := testOwnerPicker(t, map[string]dijkstraResult{
		"fast": {Cost: 50, CapacityBps: 100_000},
		"slow": {Cost: 100, CapacityBps: 10_000_000},
	})
	avail := []RouteEntry{{NodeID: "fast"}, {NodeID: "slow"}}
	for i := 0; i < 1000; i++ {
		key := selectionKey{Src: fmt.Sprintf("10.4.%d.%d", i/256, i%256), Target: "10.0.0.0/8"}
		if got := m.pickWeightedOwner(key, avail); got != "fast" {
			t.Fatalf("much slower owner selected (%s), want fast", got)
		}
	}
	// With the primary gone the standby deterministically takes over.
	if got := m.pickWeightedOwner(selectionKey{Src: "10.4.0.1", Target: "10.0.0.0/8"},
		[]RouteEntry{{NodeID: "slow"}}); got != "slow" {
		t.Fatalf("standby takeover = %q, want slow", got)
	}
}

// TestPickWeightedOwnerUnknownBounded: an unmeasured owner stays explorable
// inside the tier but receives a bounded minority share (prior 25% capacity).
func TestPickWeightedOwnerUnknownBounded(t *testing.T) {
	m := testOwnerPicker(t, map[string]dijkstraResult{
		"known":   {Cost: 50, CapacityBps: 1_000_000},
		"unknown": {Cost: 50},
	})
	avail := []RouteEntry{{NodeID: "known"}, {NodeID: "unknown"}}
	unknown := 0
	const n = 2000
	for i := 0; i < n; i++ {
		key := selectionKey{Src: fmt.Sprintf("10.5.%d.%d", i/256, i%256), Target: "10.0.0.0/8"}
		if m.pickWeightedOwner(key, avail) == "unknown" {
			unknown++
		}
	}
	if unknown == 0 {
		t.Fatal("unmeasured owner never selected; exploration is lost")
	}
	if unknown > n*35/100 {
		t.Fatalf("unmeasured owner got %d/%d, want a bounded minority share", unknown, n)
	}
}

// TestAdvertisedCapacityQuantizeAndDeadband: capacity is quantized to 2
// significant digits and only re-advertised beyond a 25% move.
func TestAdvertisedCapacityQuantizeAndDeadband(t *testing.T) {
	q := NewPeerQuality()
	if got, ok := q.AdvertisedCapacity(1_000_000, true); !ok || got != 1_000_000 {
		t.Fatalf("first advertisement = %d ok=%v", got, ok)
	}
	if got, _ := q.AdvertisedCapacity(1_100_000, true); got != 1_000_000 {
		t.Fatalf("10%% move must stay inside the deadband, got %d", got)
	}
	if got, _ := q.AdvertisedCapacity(1_500_000, true); got != 1_500_000 {
		t.Fatalf("50%% move must re-advertise, got %d", got)
	}
	if got := quantizeCapacity(123_456); got != 120_000 {
		t.Fatalf("quantizeCapacity(123456) = %d, want 120000", got)
	}
	q.UpdateCapacityStats(2_000_000)
	if got := q.CapacityStats(); got != 2_000_000 {
		t.Fatalf("CapacityStats = %d, want 2000000", got)
	}
	// Expired estimator reports 0; quality must clear the stale estimate.
	q.UpdateCapacityStats(0)
	if got := q.CapacityStats(); got != 0 {
		t.Fatalf("expired capacity not cleared: %d", got)
	}
	q.UpdateCapacityStats(2_000_000)
	q.resetToPrior()
	if got := q.CapacityStats(); got != 0 {
		t.Fatalf("resetToPrior kept capacity %d", got)
	}
}
