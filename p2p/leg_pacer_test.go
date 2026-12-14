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

// A pacer without a delivery-rate estimate must not delay anything: the
// estimate only exists once the peer acks.
func TestLegPacerNoRateNoWait(t *testing.T) {
	p, c := newTestPacer()
	if w := p.take(1400); w != 0 {
		t.Fatalf("first packet wait = %v, want 0", w)
	}
	c.advance(time.Second)
	if w := p.take(1400); w != 0 {
		t.Fatalf("wait after idle = %v, want 0", w)
	}
}

// A write batch of back-to-back datagrams must be spread at the paced rate
// instead of hitting the shaper as one burst.
func TestLegPacerSpacesDatagrams(t *testing.T) {
	p, c := newTestPacer()
	const rate = 300 << 10 // 300KB/s
	p.setRate(rate)

	const (
		packets = 40
		size    = 1400
	)
	before := c.t
	total := feed(p, c, packets, size, 0)
	got := c.t.Sub(before)
	if got != total {
		t.Fatalf("clock advanced %v, waits summed %v", got, total)
	}
	// One full datagram of burst is free; the rest is spaced at 300KB/s:
	// (40*1400 - 1500) / 300KB/s ≈ 182ms.
	if got < 150*time.Millisecond || got > 220*time.Millisecond {
		t.Fatalf("burst of %dB spread over %v, want 150-220ms", packets*size, got)
	}
}

// A sender already at the paced rate must not be throttled: the bucket refills
// as fast as it is spent.
func TestLegPacerDoesNotCapSustainedRate(t *testing.T) {
	p, c := newTestPacer()
	const rate = 300 << 10 // 300KB/s = 300B/ms
	p.setRate(rate)
	// 1400B every 4.667ms is exactly the paced rate.
	total := feed(p, c, 100, 1400, 4667*time.Microsecond)
	if total > 15*time.Millisecond {
		t.Fatalf("sustained rate throttled by %v over 100 packets", total)
	}
}

func TestLegPacerClampsRate(t *testing.T) {
	p, _ := newTestPacer()
	p.setRate(1)
	if p.rate != legPaceFloor {
		t.Fatalf("rate = %v, want floor %v", p.rate, float64(legPaceFloor))
	}
	p.setRate(1 << 40)
	if p.rate != legPaceCeil {
		t.Fatalf("rate = %v, want ceil %v", p.rate, float64(legPaceCeil))
	}
}

func TestLegPacerZeroRateParks(t *testing.T) {
	p, _ := newTestPacer()
	p.setRate(300 << 10)
	p.take(1400)
	p.setRate(0)
	if p.rate != 0 || p.tokens != 0 || !p.last.IsZero() {
		t.Fatalf("pacer not parked: rate=%v tokens=%v last=%v", p.rate, p.tokens, p.last)
	}
	if w := p.take(1400); w != 0 {
		t.Fatalf("wait while parked = %v, want 0", w)
	}
}

// The delivered-rate estimate must survive a steady state: if the pacer is
// reset from its own output it would ratchet itself down (the flaw of pacing
// from the send rate).
func TestLegPacerRateDoesNotDecay(t *testing.T) {
	p, c := newTestPacer()
	p.setRate(300 << 10)
	feed(p, c, 100, 1400, 4667*time.Microsecond)
	p.setRate(p.rate) // what the next 200ms tick feeds back
	if p.rate != 300<<10 {
		t.Fatalf("rate drifted to %v in steady state", p.rate)
	}
}

func TestLegPacerNilSafe(t *testing.T) {
	var p *legPacer
	if w := p.take(1400); w != 0 {
		t.Fatalf("nil pacer wait = %v, want 0", w)
	}
	p.setRate(300 << 10) // must not panic
}
