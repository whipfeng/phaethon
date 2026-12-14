package p2p

import (
	"sync"
	"time"
)

// Sender-side pacing for the UDP leg (docs/issues/mesh-leg-uplink-shaping.md).
//
// The leg carries whole inner IP packets, so end-to-end congestion control is
// performed by the inner TCP flows. What the leg adds is burstiness: a cwnd
// worth of inner packets reaches writeLeg back to back, and an upstream rate
// shaper with a shallow queue tail-drops that burst even when the average rate
// is below capacity. Kernel TCP avoids this with TSQ pacing; a UDP socket has
// no equivalent, so the leg smooths its own output.
//
// This is not a rate cap: the refill rate follows the measured send rate with
// headroom, so sustained throughput is unaffected (a steady sender refills
// faster than it spends and never waits). Only bursts above the pacing quantum
// are spread, which is precisely the traffic that overflows a shaper.
const (
	legPaceWindow   = 200 * time.Millisecond
	legPaceHeadroom = 1.25
	// legPaceMinRate is the observed send rate below which pacing is pointless:
	// too few datagrams to form a burst that could overflow a queue.
	legPaceMinRate  = 64 << 10 // bytes/s
	legPaceBurstMin = 2 << 10
	legPaceBurstMax = 32 << 10
	// legPaceQuantum is how much traffic may leave at full speed before the
	// bucket starts spreading; 2ms of the current rate.
	legPaceQuantum = 2 * time.Millisecond
)

type legPacer struct {
	mu       sync.Mutex
	tokens   float64 // may go negative after an over-budget take
	rate     float64 // bytes/s, 0 disables pacing
	last     time.Time
	winStart time.Time
	winBytes int
	now      func() time.Time
}

func newLegPacer() *legPacer {
	return &legPacer{now: time.Now}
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

	if p.winStart.IsZero() {
		p.winStart = now
	} else if el := now.Sub(p.winStart); el >= legPaceWindow {
		r := float64(p.winBytes) / el.Seconds()
		if r >= legPaceMinRate {
			p.rate = r * legPaceHeadroom
		} else {
			p.rate = 0
		}
		p.winBytes = 0
		p.winStart = now
	}
	p.winBytes += n

	if p.rate < legPaceMinRate {
		// Idle or trickle: no burst to smooth. Start the next active window
		// with a full bucket so a fresh flow is never throttled.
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
