package p2p

import (
	"testing"
	"time"
)

// fakeClock drives the pacer deterministically: callers advance it by the
// wait the pacer returns, exactly like a serialized send loop would.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestPacer() (*legPacer, *fakeClock) {
	c := &fakeClock{t: time.Unix(1700000000, 0)}
	p := newLegPacer()
	p.now = c.now
	return p, c
}

// feed sends n packets at a fixed interval, returning the total wait.
func feed(p *legPacer, c *fakeClock, packets, size int, interval time.Duration) time.Duration {
	var total time.Duration
	for i := 0; i < packets; i++ {
		w := p.take(size)
		total += w
		c.advance(w)
		c.advance(interval)
	}
	return total
}

func TestLegPacerIdleDoesNotWait(t *testing.T) {
	p, c := newTestPacer()
	if w := p.take(1400); w != 0 {
		t.Fatalf("first packet wait = %v, want 0", w)
	}
	c.advance(time.Second)
	if w := p.take(1400); w != 0 {
		t.Fatalf("wait after idle = %v, want 0", w)
	}
}

func TestLegPacerIgnoresTrickle(t *testing.T) {
	p, c := newTestPacer()
	// 1KB every 100ms = 10KB/s, far below legPaceMinRate: never pace.
	total := feed(p, c, 10, 1024, 100*time.Millisecond)
	if total != 0 {
		t.Fatalf("trickle paced for %v, want 0", total)
	}
}

// A burst arriving at a rate the pacer has already measured is spread over
// roughly (burst - bucket) / rate instead of leaving back to back.
func TestLegPacerSpreadsBurst(t *testing.T) {
	p, c := newTestPacer()
	// Establish ~1.2MB/s of steady traffic (1.2KB every 1ms for 300ms).
	feed(p, c, 300, 1200, time.Millisecond)

	const (
		packets = 40
		size    = 1200
	)
	before := c.t
	total := feed(p, c, packets, size, 0)
	got := c.t.Sub(before)
	if got != total {
		t.Fatalf("clock advanced %v, waits summed %v", got, total)
	}
	// Burst quantum is 2ms of the paced rate (>= 2KB). 48KB burst must be
	// spread over at least ~20ms at ~1.5MB/s; it must also not be shaped to
	// the 300ms a fixed 160KB/s pace would take.
	if got < 15*time.Millisecond || got > 60*time.Millisecond {
		t.Fatalf("burst of %dB spread over %v, want 15-60ms", packets*size, got)
	}
}

// Pacing must not throttle a sender that is already at its measured rate.
func TestLegPacerDoesNotCapSustainedRate(t *testing.T) {
	p, c := newTestPacer()
	feed(p, c, 300, 1200, time.Millisecond) // ~1.2MB/s measured
	// Same offered rate, now with pacing active: total added wait must stay
	// negligible (headroom means the bucket stays full).
	total := feed(p, c, 200, 1200, time.Millisecond)
	if total > 5*time.Millisecond {
		t.Fatalf("sustained rate throttled by %v over 200 packets", total)
	}
}

func TestLegPacerRateDecaysToIdle(t *testing.T) {
	p, c := newTestPacer()
	feed(p, c, 300, 1200, time.Millisecond)
	c.advance(3 * time.Second) // no traffic: the next window averages far below min
	if w := p.take(1200); w != 0 {
		t.Fatalf("wait after idle period = %v, want 0", w)
	}
	if p.rate != 0 {
		t.Fatalf("rate after idle = %v, want 0", p.rate)
	}
}

func TestLegPacerNilSafe(t *testing.T) {
	var p *legPacer
	if w := p.take(1400); w != 0 {
		t.Fatalf("nil pacer wait = %v, want 0", w)
	}
}
