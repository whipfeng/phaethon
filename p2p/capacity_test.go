package p2p

import (
	"testing"
	"time"
)

func TestCapacityPrimingAndBucket(t *testing.T) {
	c := &capacityState{}
	t0 := time.Unix(1_800_000_000, 0)

	c.observe(t0, 1000, 900, 1) // prime only
	if got := c.capacity(t0); got != 0 {
		t.Fatalf("capacity after priming = %d, want 0", got)
	}

	// 1 MiB delivered over 5s ≈ 209715 B/s in 1024 data-sized frames.
	c.observe(t0.Add(5*time.Second), 1000+(1<<20), 900+(1<<20), 1+1024)
	got := c.capacity(t0.Add(5 * time.Second))
	want := uint64((1 << 20) / 5)
	if got != want {
		t.Fatalf("capacity = %d, want %d", got, want)
	}
}

func TestCapacityWindowedMax(t *testing.T) {
	c := &capacityState{}
	t0 := time.Unix(1_800_000_000, 0)
	c.observe(t0, 0, 0, 0)
	c.observe(t0.Add(5*time.Second), 100<<10, 100<<10, 100) // ~20 KB/s in 1 KiB frames
	low := c.capacity(t0.Add(5 * time.Second))
	c.observe(t0.Add(10*time.Second), 100<<10+(2<<20), 100<<10+(2<<20), 100+2000) // ~419 KB/s
	high := c.capacity(t0.Add(10 * time.Second))
	if high <= low {
		t.Fatalf("windowed max did not keep the peak: low=%d high=%d", low, high)
	}
	// A later quiet period must not lower the estimate until the window expires.
	c.observe(t0.Add(15*time.Second), 100<<10+(2<<20), 100<<10+(2<<20), 100+2000)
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
	c.observe(t0, 1<<30, 1<<30, 1<<20)
	c.observe(t0.Add(5*time.Second), 1<<30+(1<<20), 1<<30+(1<<20), 1<<20+1024)
	before := c.capacity(t0.Add(5 * time.Second))
	if before == 0 {
		t.Fatal("expected a measured capacity")
	}
	// New lane generation: counters restart from zero. No negative delta and no
	// bogus multi-GB measurement.
	c.observe(t0.Add(10*time.Second), 10, 10, 1)
	if got := c.capacity(t0.Add(10 * time.Second)); got != before {
		t.Fatalf("regression changed capacity: got %d want %d", got, before)
	}
	c.observe(t0.Add(15*time.Second), 1<<20, 1<<20, 1024)
	if got := c.capacity(t0.Add(15 * time.Second)); got != (1<<20)/5 {
		t.Fatalf("post-regression capacity = %d, want %d", got, (1<<20)/5)
	}
}

func TestForwardLoss(t *testing.T) {
	c := &capacityState{}
	t0 := time.Unix(1_800_000_000, 0)
	c.observe(t0, 0, 0, 0)

	// Below the trust threshold: no verdict.
	c.observe(t0.Add(5*time.Second), 1<<10, 1<<10, 1)
	if _, ok := c.forwardLoss(t0.Add(5 * time.Second)); ok {
		t.Fatal("small sample must not produce a loss verdict")
	}

	// 1 MiB sent, 512 KiB delivered → ~0.5 loss.
	c.observe(t0.Add(10*time.Second), 1<<10+(1<<20), 1<<10+(512<<10), 1+1024)
	loss, ok := c.forwardLoss(t0.Add(10 * time.Second))
	if !ok {
		t.Fatal("expected a loss verdict")
	}
	if loss < 0.49 || loss > 0.51 {
		t.Fatalf("forward loss = %f, want ~0.5", loss)
	}

	// More delivered than sent (ack coalescing / counter skew) clamps to 0.
	c2 := &capacityState{}
	c2.observe(t0, 0, 0, 0)
	c2.observe(t0.Add(5*time.Second), 1<<20, 2<<20, 1024)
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
	c.observe(t0, 0, 0, 0)

	// 60 KiB over 5s in 1000 ACK-sized frames (≈60 B each) ≈ 12 KB/s.
	c.observe(t0.Add(5*time.Second), 60<<10, 60<<10, 1000)
	if got := c.capacity(t0.Add(5 * time.Second)); got != 0 {
		t.Fatalf("ACK-only direction reported capacity %d, want 0 (unmeasured)", got)
	}

	// The same direction with data-sized frames is a real sample.
	c.observe(t0.Add(10*time.Second), 60<<10+(300<<10), 60<<10+(300<<10), 1000+300)
	if got := c.capacity(t0.Add(10 * time.Second)); got == 0 {
		t.Fatal("data-sized frames must produce a capacity sample")
	}
}
