package p2p

import "time"

// Per-leg path MTU prober (DPLPMTUD, RFC 8899 simplified — see
// docs/plans/mesh-pmtu-mtu1300-design.md §12). Pure logic: no timers, no I/O.
// The transport drives it from its 1s tick, feeds acks from the recv loop, and
// executes the returned probe action.
//
// Search model:
//   - confirmed starts at the IPv6 minimum safe baseline (1200).
//   - Growth climbs a fixed ladder (1400 → 1450 → 1500) capped by the anchor
//     ceiling (an operator declaration, or 1500 when undeclared).
//   - A failed candidate becomes the narrowing upper bound; the search then
//     binary-searches the gap down to `granularity` bytes. Every confirmed
//     value passed a probe, so it is always a size the path actually carries.
//   - A failed candidate costs `maxRetries` attempts, then the prober waits
//     `resumeAfterFail` before probing a smaller size.
//   - A periodic full rescan re-verifies the current confirmed size (catching a
//     path that shrank) and then tries to grow again.
//   - A link/route/interface rebuild resets confirmed to baseline and rescans
//     from scratch.

const (
	pmtuBaseline = 1200 // IPv6 minimum safe MTU: probing never goes below it
	pmtuMaxCeil  = 1500 // undeclared legs probe up to a standard 1500 path
)

// pmtuLadder is the growth sequence. Rungs above the ceiling (an operator
// declaration) are skipped, so a declared 1280 leg probes straight to 1280.
var pmtuLadder = []uint16{1400, 1450, 1500}

type pmtuTimings struct {
	probeTimeout    time.Duration // wait for an ack before counting one attempt failed
	resumeAfterFail time.Duration // pause after a candidate fails, before a smaller probe
	fullRescan      time.Duration // periodic re-verify + regrow interval
	maxRetries      int           // attempts per candidate before it is declared failed
	granularity     uint16        // narrowing stops once upper-confirmed <= this
}

var defaultPMTUTimings = pmtuTimings{
	probeTimeout:    2 * time.Second,
	resumeAfterFail: 60 * time.Second,
	fullRescan:      600 * time.Second,
	maxRetries:      3,
	granularity:     8,
}

// pmtuAction is a probe the transport must emit: a FramePathProbe carrying seq
// at candidate path MTU. The zero value means "nothing to send".
type pmtuAction struct {
	send      bool
	seq       uint32
	candidate uint16
}

type pmtuProber struct {
	enabled  bool
	baseline uint16
	ceiling  uint16
	timings  pmtuTimings

	confirmed uint16

	inFlight  bool
	seq       uint32
	nextSeq   uint32
	candidate uint16
	deadline  time.Time
	retries   int

	upper    uint16    // smallest known-failed candidate this cycle (0 = none)
	verify   bool      // current probe re-verifies `confirmed` during a rescan
	resumeAt time.Time // no new probe before this (post-failure cooldown)

	searchDone   bool      // current cycle finished; waiting for the rescan timer
	fullRescanAt time.Time // when the next full rescan may start
}

func newPMTUProber(ceiling uint16, timings pmtuTimings) *pmtuProber {
	if timings.probeTimeout <= 0 {
		timings.probeTimeout = defaultPMTUTimings.probeTimeout
	}
	if timings.resumeAfterFail <= 0 {
		timings.resumeAfterFail = defaultPMTUTimings.resumeAfterFail
	}
	if timings.fullRescan <= 0 {
		timings.fullRescan = defaultPMTUTimings.fullRescan
	}
	if timings.maxRetries <= 0 {
		timings.maxRetries = defaultPMTUTimings.maxRetries
	}
	if timings.granularity == 0 {
		timings.granularity = defaultPMTUTimings.granularity
	}
	p := &pmtuProber{
		baseline: pmtuBaseline,
		ceiling:  normalizeCeiling(ceiling),
		timings:  timings,
	}
	p.confirmed = p.clampConfirmed(pmtuBaseline)
	return p
}

// normalizeCeiling maps an undeclared (0) or sub-baseline ceiling to a probed
// range. A declaration is an upper anchor; it never raises above the ladder.
func normalizeCeiling(ceiling uint16) uint16 {
	if ceiling == 0 || ceiling > pmtuMaxCeil {
		return pmtuMaxCeil
	}
	if ceiling < pmtuBaseline {
		return pmtuBaseline
	}
	return ceiling
}

func (p *pmtuProber) clampConfirmed(m uint16) uint16 {
	if m < p.baseline {
		return p.baseline
	}
	if m > p.ceiling {
		return p.ceiling
	}
	return m
}

// Enabled reports whether probing is active (both peers support it).
func (p *pmtuProber) Enabled() bool { return p.enabled }

// SetEnabled toggles probing. Enabling starts a fresh search; disabling freezes
// the current confirmed value and clears any in-flight probe.
func (p *pmtuProber) SetEnabled(enabled bool) {
	if p.enabled == enabled {
		return
	}
	p.enabled = enabled
	p.inFlight = false
	p.verify = false
	if enabled {
		p.resetSearch()
	}
}

// SetCeiling updates the anchor ceiling (operator declaration changed).
func (p *pmtuProber) SetCeiling(ceiling uint16) {
	p.ceiling = normalizeCeiling(ceiling)
	p.confirmed = p.clampConfirmed(p.confirmed)
	if p.upper > p.ceiling {
		p.upper = 0
	}
}

// Confirmed returns the largest candidate the path is known to carry.
func (p *pmtuProber) Confirmed() uint16 { return p.confirmed }

// Event resets the search after a link/route/interface rebuild: confirmed drops
// back to baseline and the full ladder is re-probed.
func (p *pmtuProber) Event(now time.Time) {
	p.inFlight = false
	p.resetSearch()
	p.resumeAt = now
}

func (p *pmtuProber) resetSearch() {
	p.confirmed = p.clampConfirmed(p.baseline)
	p.upper = 0
	p.verify = false
	p.retries = 0
	p.searchDone = false
	p.fullRescanAt = time.Time{}
}

// Tick advances the state machine. It returns a probe to send, or the zero
// action when the transport should do nothing this tick.
func (p *pmtuProber) Tick(now time.Time) pmtuAction {
	if !p.enabled {
		return pmtuAction{}
	}

	if p.inFlight {
		if now.Before(p.deadline) {
			return pmtuAction{}
		}
		// Attempt timed out.
		p.retries++
		if p.retries < p.timings.maxRetries {
			p.beginAttempt(now) // resend the same candidate with a fresh seq
			return pmtuAction{send: true, seq: p.seq, candidate: p.candidate}
		}
		p.failCandidate(now)
		return pmtuAction{} // honour the post-failure cooldown
	}

	if !p.resumeAt.IsZero() && now.Before(p.resumeAt) {
		return pmtuAction{}
	}

	// Idle: start a periodic full rescan once the current cycle is complete.
	if p.searchDone && p.confirmed > p.baseline && !p.fullRescanAt.IsZero() && !now.Before(p.fullRescanAt) {
		p.verify = true
		p.searchDone = false
		p.candidate = p.confirmed
		p.beginAttempt(now)
		return pmtuAction{send: true, seq: p.seq, candidate: p.candidate}
	}

	cand, ok := p.nextCandidate()
	if !ok {
		p.markSearchDone(now)
		return pmtuAction{}
	}
	p.candidate = cand
	p.beginAttempt(now)
	return pmtuAction{send: true, seq: p.seq, candidate: p.candidate}
}

func (p *pmtuProber) beginAttempt(now time.Time) {
	p.nextSeq++
	p.seq = p.nextSeq
	p.inFlight = true
	p.deadline = now.Add(p.timings.probeTimeout)
}

// nextCandidate picks the next size to probe, or false when the current cycle
// has converged.
func (p *pmtuProber) nextCandidate() (uint16, bool) {
	// Narrowing cycle: binary-search between the confirmed floor and the
	// smallest known-failed size.
	if p.upper != 0 {
		if p.upper <= p.confirmed {
			return 0, false
		}
		if uint32(p.upper)-uint32(p.confirmed) <= uint32(p.timings.granularity) {
			return 0, false
		}
		mid := uint16((uint32(p.confirmed) + uint32(p.upper)) / 2)
		if mid <= p.confirmed {
			mid = p.confirmed + 1
		}
		if mid >= p.upper {
			return 0, false
		}
		return mid, true
	}
	// Growth cycle: next ladder rung above confirmed, capped by the ceiling.
	for _, rung := range pmtuLadder {
		if rung > p.confirmed && rung <= p.ceiling {
			return rung, true
		}
	}
	// No rung fits between confirmed and the ceiling (e.g. declared 1280):
	// probe the ceiling directly.
	if p.confirmed < p.ceiling {
		return p.ceiling, true
	}
	return 0, false
}

// failCandidate records that `candidate` did not survive maxRetries attempts.
func (p *pmtuProber) failCandidate(now time.Time) {
	p.inFlight = false
	p.retries = 0
	if p.verify {
		// The previously confirmed size no longer passes — the path shrank.
		// Drop the floor back to baseline and narrow down toward the old value.
		old := p.confirmed
		p.confirmed = p.clampConfirmed(p.baseline)
		if old > p.confirmed {
			p.upper = old
		}
		p.verify = false
	} else {
		p.upper = p.candidate
	}
	p.resumeAt = now.Add(p.timings.resumeAfterFail)
}

// OnAck confirms the in-flight candidate. seq must match the current probe; a
// stale ack (from a resend superseded by another) is ignored. Returns true when
// an ack was applied.
func (p *pmtuProber) OnAck(now time.Time, seq uint32) bool {
	if !p.enabled || !p.inFlight || seq != p.seq {
		return false
	}
	p.confirmed = p.clampConfirmed(p.candidate)
	p.inFlight = false
	p.retries = 0
	p.verify = false
	p.resumeAt = now // a success may probe again immediately
	return true
}

// markSearchDone records that the current cycle converged at `confirmed` and
// schedules the next periodic rescan.
func (p *pmtuProber) markSearchDone(now time.Time) {
	if !p.searchDone {
		p.searchDone = true
		p.fullRescanAt = now.Add(p.timings.fullRescan)
	}
}
