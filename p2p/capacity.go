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
//	              higher, so the estimate does not ratchet itself down.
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
	capacityMinBps     = 8 << 10 // 8 KB/s
	forwardLossSlotDur = 5 * time.Second
	forwardLossSlots   = 12 // 60 seconds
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

	lastAt    time.Time
	lastTx    uint64
	lastAcked uint64
	primed    bool
}

// observe folds the current cumulative counters into the windows. It is called
// on the 50ms lane tick; new buckets are emitted once per bucket interval.
func (c *capacityState) observe(now time.Time, tx, acked uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.primed || acked < c.lastAcked || tx < c.lastTx {
		// First sample, counter regression (lane removed / a new generation),
		// or a detached flow: restart from the new baseline without emitting a
		// bogus negative delta.
		c.lastAt, c.lastTx, c.lastAcked = now, tx, acked
		c.primed = true
		return
	}
	dt := now.Sub(c.lastAt)
	if dt < capacityBucketDur {
		return
	}

	sent := tx - c.lastTx
	delivered := acked - c.lastAcked
	c.lastAt, c.lastTx, c.lastAcked = now, tx, acked

	if delivered > 0 {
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
