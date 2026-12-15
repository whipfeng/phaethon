package p2p

import (
	"sync"
	"time"
)

// Directional link capacity and forward-loss measurement
// (docs/plans/mesh-link-capacity-routing.md).
//
// The sender already counts cumulative payload written per flow (laneFlow.tx)
// and the peer reports cumulative payload read back with FrameLaneAck
// (laneFlow.acked). Sampling both on the lane tick turns them into the two
// routing signals the topology needs:
//
//	capacityBps — delivered bytes/s, windowed max over 10 minutes (BBR btlBw
//	              style). A max filter is the queue-free estimate: our own
//	              pacing and cross traffic can only make a sample lower, never
//	              higher, so the estimate does not ratchet itself down. Only a
//	              direction that actually sent data-sized frames is sampled;
//	              an ACK-only direction is unknown, not slow.
//	forwardLoss — (sent − delivered)/sent over the last 60s. This is the
//	              forward direction's own loss, unlike ping loss, which
//	              measures the reverse direction's ability to return a pong.
//
// Both are measurement only. They never feed the transport's pacing and never
// re-enter link cost (the load→cost feedback that caused topology oscillation
// was removed in 8d8c6644); capacity is consumed by owner selection only.

const (
	capacityBucketDur     = 5 * time.Second
	capacityWindowBuckets = 120 // 10 minutes
	// capacityMinBps floors a bucket: an idle link or an ack-report gap is not
	// a sample of the bottleneck.
	capacityMinBps = 8 << 10 // 8 KB/s
	// capacityMinMeanFrameBytes is the offer gate. Delivered bytes/s only says
	// something about the link when the direction actually carried data-plane
	// bulk: a direction that sent ACK-sized frames carried the reverse flow's
	// acknowledgements, so its rate is an echo, not a bandwidth sample. 512 B
	// sits between an inner TCP ACK with headers (~60 B) and a full-MSS data
	// frame (>1 KB).
	capacityMinMeanFrameBytes = 512
	// capacityIdleTickRatio is the app-limited gate, the BBR is_app_limited
	// analogue. A direction whose outbound queues are empty and whose credit
	// gate is open is limited by the application, not the path, so its
	// delivered rate understates the link and must not enter the windowed max.
	// Ticks arrive every 50ms; an interval is app-limited when more than
	// 1/capacityIdleTickRatio of them saw no offered backlog (10% tolerance for
	// burst boundaries).
	capacityIdleTickRatio = 10
	forwardLossSlotDur    = 5 * time.Second
	forwardLossSlots      = 12 // 60 seconds
	// forwardLossMinSent is the traffic needed in the window before the
	// forward-loss ratio is trusted; below it the caller falls back to ping
	// loss (a near-idle link cannot measure delivery loss).
	forwardLossMinSent = 32 << 10
)

type capacityBucket struct {
	at  time.Time
	bps uint64
}

type forwardLossSlot struct {
	sent      uint64
	delivered uint64
	at        time.Time
}

// capacityState aggregates the link's flow counters into the windowed capacity
// and forward-loss estimates. One instance per stripeTransport (link).
type capacityState struct {
	mu sync.Mutex

	buckets [capacityWindowBuckets]capacityBucket
	head    int
	n       int

	slots    [forwardLossSlots]forwardLossSlot
	slotHead int
	slotN    int

	lastAt     time.Time
	lastTx     uint64
	lastAcked  uint64
	lastFrames uint64
	primed     bool

	// intervalTicks/idleTicks classify the current bucket interval. idleTicks
	// counts ticks on which the sender had nothing queued and its credit gate
	// was open (application-limited); both reset whenever an interval is
	// evaluated.
	intervalTicks int
	idleTicks     int
}

// observe folds the current cumulative counters into the windows. It is called
// on the 50ms lane tick; new buckets are emitted once per bucket interval.
// busy reports whether the direction had data waiting on the path at this
// instant — locally queued, blocked by the peer credit gate, or in flight but
// not yet reported delivered. An interval with more than
// 1/capacityIdleTickRatio idle ticks is app-limited and is not sampled.
func (c *capacityState) observe(now time.Time, tx, acked, frames uint64, busy bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.primed || acked < c.lastAcked || tx < c.lastTx || frames < c.lastFrames {
		// First sample, counter regression (lane removed / a new generation),
		// or a detached flow: restart from the new baseline without emitting a
		// bogus negative delta.
		c.lastAt, c.lastTx, c.lastAcked, c.lastFrames = now, tx, acked, frames
		c.intervalTicks, c.idleTicks = 0, 0
		c.primed = true
		return
	}
	c.intervalTicks++
	if !busy {
		c.idleTicks++
	}
	dt := now.Sub(c.lastAt)
	if dt < capacityBucketDur {
		return
	}

	sent := tx - c.lastTx
	delivered := acked - c.lastAcked
	sentFrames := frames - c.lastFrames
	appLimited := c.idleTicks*capacityIdleTickRatio > c.intervalTicks
	c.lastAt, c.lastTx, c.lastAcked, c.lastFrames = now, tx, acked, frames
	c.intervalTicks, c.idleTicks = 0, 0

	// Offer gate: only a direction that sent data-sized frames sampled the
	// link. An ACK-only direction stays unmeasured (0) instead of being
	// recorded as "slow", which is what let the undirected pair merge turn the
	// reverse flow's ACK rate into the link's capacity. An app-limited
	// interval is likewise unmeasured: the path may have had more to give than
	// the sender asked for.
	hasOffer := sentFrames > 0 && sent/sentFrames >= capacityMinMeanFrameBytes
	if delivered > 0 && hasOffer && !appLimited {
		if bps := uint64(float64(delivered) / dt.Seconds()); bps >= capacityMinBps {
			c.buckets[c.head] = capacityBucket{at: now, bps: bps}
			c.head = (c.head + 1) % capacityWindowBuckets
			if c.n < capacityWindowBuckets {
				c.n++
			}
		}
	}
	if sent > 0 {
		c.slots[c.slotHead] = forwardLossSlot{sent: sent, delivered: delivered, at: now}
		c.slotHead = (c.slotHead + 1) % forwardLossSlots
		if c.slotN < forwardLossSlots {
			c.slotN++
		}
	}
}

// capacity returns the highest delivered rate in the 10-minute window
// (0 = never measured).
func (c *capacityState) capacity(now time.Time) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	cutoff := now.Add(-capacityWindowBuckets * capacityBucketDur)
	var best uint64
	for i := 0; i < c.n; i++ {
		b := c.buckets[i]
		if b.at.Before(cutoff) {
			continue
		}
		if b.bps > best {
			best = b.bps
		}
	}
	return best
}

// forwardLoss returns the forward delivery loss over the last 60s. ok=false
// when too few bytes crossed the link to judge (caller falls back to ping
// loss). A stable in-flight backlog cancels out of sent−delivered; a growing
// one biases the ratio high, which errs on the side of a more expensive link.
func (c *capacityState) forwardLoss(now time.Time) (float64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cutoff := now.Add(-forwardLossSlots * forwardLossSlotDur)
	var sent, delivered uint64
	for i := 0; i < c.slotN; i++ {
		s := c.slots[i]
		if s.at.Before(cutoff) {
			continue
		}
		sent += s.sent
		if s.delivered >= s.sent {
			delivered += s.sent
		} else {
			delivered += s.delivered
		}
	}
	if sent < forwardLossMinSent {
		return 0, false
	}
	loss := 1 - float64(delivered)/float64(sent)
	if loss < 0 {
		loss = 0
	}
	if loss > 1 {
		loss = 1
	}
	return loss, true
}
