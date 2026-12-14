package p2p

import (
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Sender-side pacing for the async (UDP) leg
// (docs/issues/mesh-leg-uplink-shaping.md).
//
// The leg emits one sealed datagram per inner packet with no kernel pacing, so
// a write batch leaves back to back and tail-drops on an upstream shaper even
// when the average rate is below capacity. The rate fed here is the peer's
// acknowledged delivery rate (lane ACK, BBR-style windowed max): an estimate of
// the path, not of our own output. That distinction is the whole point — a
// pacer driven by its own send rate can never throttle below the bottleneck,
// which is exactly what a shallow shaper needs.
const (
	legPaceQuantum  = 1 * time.Millisecond
	legPaceBurstMin = 1500 // one full-size datagram
	legPaceBurstMax = 32 << 10
	legPaceFloor    = 64 << 10  // bytes/s
	legPaceCeil     = 256 << 20 // bytes/s
)

// legPacing is the runtime switch (admin API). On by default: every async
// carrier should be paced. PHAETHON_LEG_PACE_OFF=1 disables it at startup for
// A/B runs against an otherwise unchanged peer.
var legPacing atomic.Bool

func init() {
	legPacing.Store(true)
	switch strings.ToLower(strings.TrimSpace(os.Getenv("PHAETHON_LEG_PACE_OFF"))) {
	case "1", "true", "on":
		legPacing.Store(false)
	}
}

func SetLanePacingEnabled(on bool) { legPacing.Store(on) }
func LanePacingEnabled() bool      { return legPacing.Load() }

type legPacer struct {
	mu     sync.Mutex
	rate   float64 // bytes/s, 0 disables pacing
	tokens float64
	last   time.Time
	now    func() time.Time
}

func newLegPacer() *legPacer {
	return &legPacer{now: time.Now}
}

// setRate installs a delivery-rate estimate. A zero or negative value parks the
// pacer (no estimate yet, or pacing switched off); it must never be applied as
// a stop.
func (p *legPacer) setRate(rate float64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if rate <= 0 {
		p.rate, p.tokens, p.last = 0, 0, time.Time{}
		return
	}
	if rate < legPaceFloor {
		rate = legPaceFloor
	}
	if rate > legPaceCeil {
		rate = legPaceCeil
	}
	p.rate = rate
}

func (p *legPacer) burst() float64 {
	b := p.rate * legPaceQuantum.Seconds()
	if b < legPaceBurstMin {
		b = legPaceBurstMin
	}
	if b > legPaceBurstMax {
		b = legPaceBurstMax
	}
	return b
}

// take accounts one datagram and returns how long the caller must wait before
// writing it. A zero duration means "write now".
func (p *legPacer) take(n int) time.Duration {
	if p == nil || n <= 0 {
		return 0
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.rate <= 0 {
		p.tokens = 0
		p.last = time.Time{}
		return 0
	}

	burst := p.burst()
	if p.last.IsZero() {
		p.tokens = burst
	} else {
		p.tokens += now.Sub(p.last).Seconds() * p.rate
		if p.tokens > burst {
			p.tokens = burst
		}
	}
	p.last = now
	p.tokens -= float64(n)
	if p.tokens >= 0 {
		return 0
	}
	wait := time.Duration(-p.tokens / p.rate * float64(time.Second))
	p.tokens = 0
	// Account for the sleep so the next take refills from the wake-up time.
	p.last = now.Add(wait)
	return wait
}
