package mesh

import (
	"testing"
	"time"
)

// The routing metric must not price a link by the queue its own traffic
// builds: a long-lived bulk flow would otherwise raise the link's cost, SPF would
// abandon it mid-flow, and the reroute itself becomes the instability.

func TestRoutingCostStableUnderQueueingBurst(t *testing.T) {
	m := g1Manager(t)
	sender := &linkTestSender{nodeID: "peer", proxy: "leg", localSeq: 1, remoteQ: 2}
	q := m.qualityTracker.Get("peer", 1)

	now := time.Now()
	q.clock = func() time.Time { return now }

	q.UpdateACKStats(30*time.Millisecond, 0, 0, 20)
	baseCost, ok := linkCostForPeer(m, sender)
	if !ok || baseCost != 30 {
		t.Fatalf("idle cost = %v/%v, want 30/true", baseCost, ok)
	}

	// Bulk load: every sample in the same minute is queue-inflated.
	for i := 0; i < 20; i++ {
		q.UpdateACKStats(80*time.Millisecond, 0, 0, 20)
	}

	if rtt, _, _ := q.RoutingStats(); rtt != 30*time.Millisecond {
		t.Fatalf("routing rtt floor = %v, want 30ms (queue-free baseline)", rtt)
	}
	if cost, _ := linkCostForPeer(m, sender); cost != baseCost {
		t.Fatalf("cost moved under own traffic: %v -> %v", baseCost, cost)
	}
	if adv := q.AdvertisedCost(baseCost, true); adv != 30 {
		t.Fatalf("advertised cost = %d, want 30", adv)
	}

	// The queue is still observable for display/diagnostics.
	if srtt, _, _, _ := q.StatsWithConfidence(); srtt != 80*time.Millisecond {
		t.Fatalf("display srtt = %v, want live 80ms", srtt)
	}
}

func TestRoutingRTTFloorExpiresAfterWindow(t *testing.T) {
	q := NewPeerQuality()
	now := time.Now()
	q.clock = func() time.Time { return now }

	q.UpdateACKStats(30*time.Millisecond, 0, 0, 20)
	for i := 0; i < rttFloorBuckets; i++ {
		now = now.Add(rttFloorBucketDur)
		q.UpdateACKStats(80*time.Millisecond, 0, 0, 20)
	}
	if rtt, _, _ := q.RoutingStats(); rtt != 80*time.Millisecond {
		t.Fatalf("rtt floor after 10 minutes = %v, want 80ms", rtt)
	}
}

func TestRoutingCostIgnoresEgressSojourn(t *testing.T) {
	m := g1Manager(t)
	sender := &linkTestSender{nodeID: "peer", proxy: "leg", localSeq: 1, remoteQ: 2}
	q := m.qualityTracker.Get("peer", 1)
	// Freeze the clock: confidence decays with wall time, so without it the
	// two cost reads differ by a few ppb and the assertion below flakes.
	now := time.Now()
	q.clock = func() time.Time { return now }
	q.UpdateACKStats(40*time.Millisecond, 0, 0, 20)

	without, _ := linkCostForPeer(m, sender)
	q.UpdateEgressStats(0, 900)
	with, _ := linkCostForPeer(m, sender)
	if with != without {
		t.Fatalf("sojourn changed routing cost: %v -> %v", without, with)
	}
}

func TestRoutingLossSmoothedAcrossPulls(t *testing.T) {
	q := NewPeerQuality()
	q.UpdateACKStats(30*time.Millisecond, 0, 0, 20)
	if adv := q.AdvertisedCost(30, true); adv != 30 {
		t.Fatalf("baseline advertise = %d, want 30", adv)
	}

	// One fully-lossy ping window must not immediately reprice the link to
	// the full loss ratio; it only moves the smoothed loss by alpha.
	q.UpdateACKStats(30*time.Millisecond, 1.0, 0, 20)
	_, loss, _ := q.RoutingStats()
	if loss != routingLossAlpha {
		t.Fatalf("smoothed loss = %v, want %v", loss, routingLossAlpha)
	}
	if adv := q.AdvertisedCost(linkCost(30, loss, 0, 0, 1.0), true); adv != 30 {
		t.Fatalf("transient loss repriced link to %d, want 30", adv)
	}
}
