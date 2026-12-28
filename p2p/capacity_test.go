package p2p

import (
	"testing"
	"time"
)

func TestCapacityPrimingAndBucket(t *testing.T) {
	c := &capacityState{}
	t0 := time.Unix(1_800_000_000, 0)

	c.observe(t0, 1000, 900, 1, true) // prime only
	if got := c.capacity(t0); got != 0 {
		t.Fatalf("capacity after priming = %d, want 0", got)
	}

	// 1 MiB delivered over 5s ≈ 209715 B/s in 1024 data-sized frames.
	c.observe(t0.Add(5*time.Second), 1000+(1<<20), 900+(1<<20), 1+1024, true)
	got := c.capacity(t0.Add(5 * time.Second))
	want := uint64((1 << 20) / 5)
	if got != want {
		t.Fatalf("capacity = %d, want %d", got, want)
	}
}

func TestCapacityWindowedMax(t *testing.T) {
	c := &capacityState{}
	t0 := time.Unix(1_800_000_000, 0)
	c.observe(t0, 0, 0, 0, true)
	c.observe(t0.Add(5*time.Second), 100<<10, 100<<10, 100, true) // ~20 KB/s in 1 KiB frames
	low := c.capacity(t0.Add(5 * time.Second))
	c.observe(t0.Add(10*time.Second), 100<<10+(2<<20), 100<<10+(2<<20), 100+2000, true) // ~419 KB/s
	high := c.capacity(t0.Add(10 * time.Second))
	if high <= low {
		t.Fatalf("windowed max did not keep the peak: low=%d high=%d", low, high)
	}
	// A later quiet period must not lower the estimate until the window expires.
	c.observe(t0.Add(15*time.Second), 100<<10+(2<<20), 100<<10+(2<<20), 100+2000, true)
	if got := c.capacity(t0.Add(15 * time.Second)); got != high {
		t.Fatalf("quiet sample lowered capacity: got %d want %d", got, high)
	}
	if got := c.capacity(t0.Add(15*time.Second + 11*time.Minute)); got != 0 {
		t.Fatalf("capacity after window expiry = %d, want 0", got)
	}
}

func TestCapacityCounterRegressionRebaselines(t *testing.T) {
	c := &capacityState{}
	t0 := time.Unix(1_800_000_000, 0)
	c.observe(t0, 1<<30, 1<<30, 1<<20, true)
	c.observe(t0.Add(5*time.Second), 1<<30+(1<<20), 1<<30+(1<<20), 1<<20+1024, true)
	before := c.capacity(t0.Add(5 * time.Second))
	if before == 0 {
		t.Fatal("expected a measured capacity")
	}
	// New lane generation: counters restart from zero. No negative delta and no
	// bogus multi-GB measurement.
	c.observe(t0.Add(10*time.Second), 10, 10, 1, true)
	if got := c.capacity(t0.Add(10 * time.Second)); got != before {
		t.Fatalf("regression changed capacity: got %d want %d", got, before)
	}
	c.observe(t0.Add(15*time.Second), 1<<20, 1<<20, 1024, true)
	// Two adjacent buckets are pair-averaged to damp ACK-burst spikes; the
	// 10-byte regression baseline difference costs at most 1 B/s.
	want := uint64((1 << 20) / 5)
	if got := c.capacity(t0.Add(15 * time.Second)); got+2 < want || got > want {
		t.Fatalf("post-regression capacity = %d, want ~%d", got, want)
	}
}

func TestForwardLoss(t *testing.T) {
	c := &capacityState{}
	t0 := time.Unix(1_800_000_000, 0)
	c.observe(t0, 0, 0, 0, true)

	// Below the trust threshold: no verdict.
	c.observe(t0.Add(5*time.Second), 1<<10, 1<<10, 1, true)
	if _, ok := c.forwardLoss(t0.Add(5 * time.Second)); ok {
		t.Fatal("small sample must not produce a loss verdict")
	}

	// 1 MiB sent, 512 KiB delivered → ~0.5 loss.
	c.observe(t0.Add(10*time.Second), 1<<10+(1<<20), 1<<10+(512<<10), 1+1024, true)
	loss, ok := c.forwardLoss(t0.Add(10 * time.Second))
	if !ok {
		t.Fatal("expected a loss verdict")
	}
	if loss < 0.49 || loss > 0.51 {
		t.Fatalf("forward loss = %f, want ~0.5", loss)
	}

	// More delivered than sent (ack coalescing / counter skew) clamps to 0.
	c2 := &capacityState{}
	c2.observe(t0, 0, 0, 0, true)
	c2.observe(t0.Add(5*time.Second), 1<<20, 2<<20, 1024, true)
	loss, ok = c2.forwardLoss(t0.Add(5 * time.Second))
	if !ok || loss != 0 {
		t.Fatalf("clamped loss = %f ok=%v, want 0/true", loss, ok)
	}
}

// TestCapacityIgnoresAckOnlyDirection: a direction that only carried ACK-sized
// frames delivered a plausible tens-of-KB/s rate, but that rate is an echo of
// the reverse flow, not a bandwidth sample. It must stay unmeasured (0) so the
// undirected pair merge cannot promote it to link capacity.
func TestCapacityIgnoresAckOnlyDirection(t *testing.T) {
	c := &capacityState{}
	t0 := time.Unix(1_800_000_000, 0)
	c.observe(t0, 0, 0, 0, true)

	// 60 KiB over 5s in 1000 ACK-sized frames (≈60 B each) ≈ 12 KB/s.
	c.observe(t0.Add(5*time.Second), 60<<10, 60<<10, 1000, true)
	if got := c.capacity(t0.Add(5 * time.Second)); got != 0 {
		t.Fatalf("ACK-only direction reported capacity %d, want 0 (unmeasured)", got)
	}

	// The same direction with data-sized frames is a real sample.
	c.observe(t0.Add(10*time.Second), 60<<10+(300<<10), 60<<10+(300<<10), 1000+300, true)
	if got := c.capacity(t0.Add(10 * time.Second)); got == 0 {
		t.Fatal("data-sized frames must produce a capacity sample")
	}
}

// feedInterval calls observe on 500ms ticks for one bucket interval, marking
// the given tick indexes idle (application-limited). Counters continue from
// the supplied baselines so consecutive intervals accumulate like a live link.
func feedInterval(c *capacityState, start time.Time, baseTx, baseFrames uint64, idle map[int]bool) (time.Time, uint64, uint64) {
	const ticks = 10 // 5s / 500ms per tick
	tx, frames := baseTx, baseFrames
	for i := 1; i <= ticks; i++ {
		tx = baseTx + uint64(i)*(1<<20)/ticks
		frames = baseFrames + uint64(i)*1024/ticks
		c.observe(start.Add(time.Duration(i)*500*time.Millisecond), tx, tx, frames, !idle[i])
	}
	return start.Add(5 * time.Second), tx, frames
}

// TestCapacitySkipsAppLimitedInterval: data crossed the link at a plausible
// rate, but the sender never had a backlog, so the path may have had more to
// give. That interval must not become the link's capacity estimate.
func TestCapacitySkipsAppLimitedInterval(t *testing.T) {
	c := &capacityState{}
	t0 := time.Unix(1_800_000_000, 0)
	c.observe(t0, 0, 0, 0, true)
	idle := map[int]bool{}
	for i := 1; i <= 10; i++ {
		idle[i] = true
	}
	end, tx, frames := feedInterval(c, t0, 0, 0, idle)
	if got := c.capacity(end); got != 0 {
		t.Fatalf("app-limited interval reported capacity %d, want 0", got)
	}

	// A fully backlogged interval afterwards is a real sample.
	end2, _, _ := feedInterval(c, end, tx, frames, nil)
	if got := c.capacity(end2); got == 0 {
		t.Fatal("backlogged interval must produce a capacity sample")
	}
}

// TestCapacityAppLimitedBurstTolerance: a single idle tick in ten is a burst
// boundary, not an app-limited interval; two is the majority signal.
func TestCapacityAppLimitedBurstTolerance(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)

	one := &capacityState{}
	one.observe(t0, 0, 0, 0, true)
	end, _, _ := feedInterval(one, t0, 0, 0, map[int]bool{3: true})
	if got := one.capacity(end); got == 0 {
		t.Fatal("1 idle tick in 10 must still sample")
	}

	two := &capacityState{}
	two.observe(t0, 0, 0, 0, true)
	end, _, _ = feedInterval(two, t0, 0, 0, map[int]bool{3: true, 7: true})
	if got := two.capacity(end); got != 0 {
		t.Fatalf("2 idle ticks in 10 must be app-limited, got capacity %d", got)
	}
}

// TestLinkBacklog: the busy signal must see a full pipe, not just full local
// queues. A bulk sender on a slow carrier has empty queues while the kernel
// send buffer holds a bandwidth-delay product of unacked bytes; treating that
// as idle discarded every bulk interval (regression found 2026-12-15).
func TestLinkBacklog(t *testing.T) {
	const open = int64(1 << 62)
	cases := []struct {
		name            string
		primaryQ, laneQ int
		credit          int64
		tx, acked       uint64
		want            bool
	}{
		{"idle link", 0, 0, open, 1000, 1000, false},
		{"primary queue", 1, 0, open, 1000, 1000, true},
		{"lane queue", 0, 2, open, 1000, 1000, true},
		{"credit closed", 0, 0, 0, 1000, 1000, true},
		{"in flight, queues drained", 0, 0, open, 1000 + (1 << 20), 1000, true},
	}
	for _, tc := range cases {
		if got := linkBacklog(tc.primaryQ, tc.laneQ, tc.credit, tc.tx, tc.acked); got != tc.want {
			t.Fatalf("%s: linkBacklog = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestCapacityShorterWindow: the recent-peak window is now 120s; samples
// older than that no longer contribute once the link is active again.
func TestCapacityShorterWindow(t *testing.T) {
	c := &capacityState{}
	t0 := time.Unix(1_800_000_000, 0)
	c.observe(t0, 0, 0, 0, true)
	c.observe(t0.Add(5*time.Second), 4<<20, 4<<20, 4000, true) // ~838 KB/s peak
	if got := c.capacity(t0.Add(5 * time.Second)); got == 0 {
		t.Fatal("expected a peak sample")
	}
	// A gentle sample 150s later: the old peak is outside the 120s window.
	baseTx := uint64(4 << 20)
	c.observe(t0.Add(150*time.Second), baseTx, baseTx, 4001, true) // re-prime baseline
	c.observe(t0.Add(155*time.Second), baseTx+(1<<20), baseTx+(1<<20), 4001+1024, true)
	got := c.capacity(t0.Add(155 * time.Second))
	if got > uint64((1<<20)/5)*3/2 {
		t.Fatalf("old peak still in window: got %d, want ~%d", got, (1<<20)/5)
	}
}

// TestCapacityIdleExpiry: capacity expires to 0 after 3 minutes without a
// sample, while a short lull keeps the last peak.
func TestCapacityIdleExpiry(t *testing.T) {
	c := &capacityState{}
	t0 := time.Unix(1_800_000_000, 0)
	c.observe(t0, 0, 0, 0, true)
	c.observe(t0.Add(5*time.Second), 1<<20, 1<<20, 1024, true)
	at := t0.Add(5 * time.Second)
	if got := c.capacity(at.Add(2 * time.Minute)); got == 0 {
		t.Fatal("2 min lull should still report the last peak")
	}
	if got := c.capacity(at.Add(capacityIdleTTL + time.Second)); got != 0 {
		t.Fatalf("capacity after idle TTL = %d, want 0", got)
	}
}

// TestCapacitySmoothsAckBurstSpike: one bucket inflated ~2x by batched peer
// acks must not become the estimate when neighbours show the real rate.
func TestCapacitySmoothsAckBurstSpike(t *testing.T) {
	c := &capacityState{}
	t0 := time.Unix(1_800_000_000, 0)
	c.observe(t0, 0, 0, 0, true)
	// Two normal buckets of 1 MiB/5s (~209 KB/s).
	c.observe(t0.Add(5*time.Second), 1<<20, 1<<20, 1024, true)
	c.observe(t0.Add(10*time.Second), 2<<20, 2<<20, 2048, true)
	normal := c.capacity(t0.Add(10 * time.Second))
	// A 2 MiB bucket immediately after (batched acks) would be ~419 KB/s raw.
	c.observe(t0.Add(15*time.Second), 4<<20, 4<<20, 4096, true)
	got := c.capacity(t0.Add(15 * time.Second))
	if got >= uint64(4<<20)/5*9/10 {
		t.Fatalf("single ack-burst bucket not damped: got %d, raw spike %d", got, uint64(4<<20)/5)
	}
	if got < normal {
		t.Fatalf("smoothed peak fell below sustained rate: got %d, normal %d", got, normal)
	}
}
