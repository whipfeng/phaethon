package mesh

import (
	"fmt"
	"math"
	"sync"
	"time"
)

// PeerQuality tracks the link quality to a direct peer using ACK-based passive measurement.
type PeerQuality struct {
	mu sync.RWMutex

	// ACK-based passive measurement (v7)
	ackRTT         time.Duration // smoothed RTT from ACK-based measurement
	ackLossRate    float64       // loss rate from ACK-based measurement
	ackJitter      time.Duration // jitter (RTT standard deviation)
	ackSampleCount int           // number of samples in the window
	ackUpdated     time.Time     // last time ACK stats were updated
	ackMeasured    bool          // real ACK sample, not the unprobed prior

	// Egress health (Phase B): locally-observed forwarding health to this
	// peer, pulled from the p2p layer's drop-window/sojourn measurement.
	// Observation only — queueing delay is a congestion signal owned by the
	// transport, not a link property SPF may route on (see RoutingStats).
	dropRate  float64 // queue drop rate (0.0-1.0)
	sojournMs float64 // EMA of enqueue→write delay (ms)

	// Carrier TCP retransmission rate (Linux TCP_INFO), sampled by delta on
	// each stats pull. This is the real link signal; ackLossRate above is the
	// application-level ping loss, which TCP retransmission hides.
	tcpSegs, tcpRetrans uint64
	tcpRate             float64
	tcpHave             bool

	// Routing metric inputs. The advertised/Dijkstra cost must be stable on
	// the timescale of a bulk transfer, otherwise the link's own traffic
	// inflates its cost and SPF abandons it mid-flow (positive feedback).
	//   rttFloor: queue-free propagation baseline, min RTT per minute over the
	//             last 10 minutes (same LEDBAT base-delay history as laneFlow).
	//   lossEMA:  loss smoothed across ~1 minute of stats pulls so one loss
	//             burst cannot re-advertise the link.
	lossEMA    float64
	lossSet    bool
	rttFloor   [rttFloorBuckets]time.Duration
	rttFloorAt time.Time

	// clock is time.Now; tests override it to exercise the 10-minute floor.
	clock func() time.Time

	// Advertised link cost (gossip v2 G3 修订): the quantized Dijkstra cost
	// flooded in this link's LSA. The 15% deadband around the advertised
	// value keeps ping-cycle noise from bumping the LSA version.
	advCost    uint32
	advCostSet bool

	// Directional capacity (docs/plans/mesh-link-capacity-routing.md): the
	// delivered-rate estimate measured by the p2p layer, quantized and
	// deadbanded before it enters the LSA. Capacity is an owner-selection
	// input only; it never changes the SPF cost, so it cannot recreate the
	// load→cost feedback loop.
	capacityBps    uint64
	advCapacityBps uint64
	advCapacitySet bool
}

// defaultAckRTT is the prior estimate for an unprobed link, injected as a
// virtual first sample so upper layers never see a zero sentinel.
const defaultAckRTT = 100 * time.Millisecond

// Routing RTT baseline: minimum RTT per minute over the last 10 minutes. A
// minimum is the queue-free propagation estimate: our own bulk traffic can
// only add queueing delay, never remove propagation delay, so the floor stays
// put while the link is busy and SPF keeps the carrier it already chose.
const (
	rttFloorBuckets   = 10
	rttFloorBucketDur = time.Minute
)

// routingLossAlpha smooths the ping loss window across stats pulls (10s), so
// the advertised cost reacts to persistent loss, not to a single burst.
const routingLossAlpha = 0.2

func (q *PeerQuality) now() time.Time {
	if q.clock != nil {
		return q.clock()
	}
	return time.Now()
}

// foldRTTFloorLocked keeps the per-minute RTT minima over the last 10 minutes.
func (q *PeerQuality) foldRTTFloorLocked(rtt time.Duration, now time.Time) {
	if rtt <= 0 {
		return
	}
	if q.rttFloorAt.IsZero() || now.Sub(q.rttFloorAt) >= rttFloorBucketDur {
		copy(q.rttFloor[1:], q.rttFloor[:rttFloorBuckets-1])
		q.rttFloor[0] = rtt
		q.rttFloorAt = now
		return
	}
	if q.rttFloor[0] == 0 || rtt < q.rttFloor[0] {
		q.rttFloor[0] = rtt
	}
}

// rttFloorLocked returns the lowest observed RTT in the 10-minute window
// (0 when the link has never been measured).
func (q *PeerQuality) rttFloorLocked() time.Duration {
	var m time.Duration
	for _, b := range q.rttFloor {
		if b > 0 && (m == 0 || b < m) {
			m = b
		}
	}
	return m
}

// RoutingStats returns the load-stable inputs for the routing metric: the
// queue-free RTT floor and the long-window loss rate. Queueing delay and
// egress queue depth are deliberately excluded — feeding them into SPF makes
// a link punish itself under its own traffic, which is exactly the oscillation
// the transport layer's pacing is meant to absorb.
func (q *PeerQuality) RoutingStats() (rtt time.Duration, loss, confidence float64) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	rtt = q.rttFloorLocked()
	if rtt <= 0 {
		// Preserve the unprobed-link prior (§A1): a fresh tracker still
		// reports the 100ms prior with confidence 0.1 (cost ≈1000).
		rtt = q.ackRTT
	}
	loss = q.lossEMA
	confidence = q.calculateConfidence()
	return
}

// NewPeerQuality creates a new PeerQuality tracker seeded with the
// unprobed-link prior (design: link_quality_v2_congestion_aware §A1).
func NewPeerQuality() *PeerQuality {
	q := &PeerQuality{}
	q.resetToPrior()
	return q
}

// resetToPrior restores the unprobed-link prior values.
func (q *PeerQuality) resetToPrior() {
	q.ackRTT = defaultAckRTT
	q.ackLossRate = 0
	q.ackJitter = 0
	q.ackSampleCount = 1
	q.ackUpdated = time.Now()
	q.ackMeasured = false
	q.tcpSegs, q.tcpRetrans, q.tcpRate, q.tcpHave = 0, 0, 0, false
	q.advCost, q.advCostSet = 0, false
	q.lossEMA, q.lossSet = 0, false
	q.capacityBps, q.advCapacityBps, q.advCapacitySet = 0, 0, false
	q.rttFloor = [rttFloorBuckets]time.Duration{}
	q.rttFloorAt = time.Time{}
}

// quantizeLinkCost rounds a link cost to 2 significant digits so oscillating
// measurements map to the same bucket and the LSA content stays stable.
func quantizeLinkCost(c float64) uint32 {
	if c <= 0 {
		return 0
	}
	if c > math.MaxUint32 {
		return math.MaxUint32
	}
	step := math.Pow(10, math.Floor(math.Log10(c))-1)
	q := math.Round(c/step) * step
	if q < 1 {
		q = 1
	}
	return uint32(q + 0.5)
}

// costAdvertiseDeadband is the minimum relative move of the quantized cost
// required before the origin re-advertises it. This source-side deadband is the
// sole flap damper: routing itself is pure SPF over the flooded values, so all
// nodes compute on the identical graph and no next-hop hysteresis is applied.
const costAdvertiseDeadband = 0.15

// AdvertisedCost quantizes the measured link cost and applies the 15%
// advertising deadband around the currently advertised value. hasData=false
// collapses to 0 (consumers apply the no-data baseline).
func (q *PeerQuality) AdvertisedCost(rawCost float64, hasData bool) uint32 {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !hasData || rawCost <= 0 {
		q.advCost, q.advCostSet = 0, true
		return 0
	}
	qc := quantizeLinkCost(rawCost)
	if !q.advCostSet {
		q.advCost, q.advCostSet = qc, true
		return qc
	}
	delta := math.Abs(float64(qc) - float64(q.advCost))
	if delta >= math.Max(20, float64(q.advCost)*costAdvertiseDeadband) {
		q.advCost, q.advCostSet = qc, true
		return qc
	}
	return q.advCost
}

// Stats returns a snapshot of the quality metrics.
// Returns ACK-based passive measurement (srtt, lossRate, jitter).
func (q *PeerQuality) Stats() (avgRTT time.Duration, loss, jitter float64) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	return q.ackRTT, q.ackLossRate, float64(q.ackJitter) / float64(time.Millisecond)
}

// DisplayStats returns measured ACK quality for presentation. The unprobed
// routing prior is deliberately excluded so it cannot appear as a real RTT.
func (q *PeerQuality) DisplayStats() (srtt time.Duration, loss float64, valid bool) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	return q.ackRTT, q.ackLossRate, q.ackMeasured && q.ackRTT > 0
}

// StatsWithConfidence returns quality metrics with confidence score.
func (q *PeerQuality) StatsWithConfidence() (avgRTT time.Duration, loss, jitter float64, confidence float64) {
	q.mu.RLock()
	defer q.mu.RUnlock()

	avgRTT = q.ackRTT
	loss = q.ackLossRate
	jitter = float64(q.ackJitter) / float64(time.Millisecond)
	confidence = q.calculateConfidence()

	return
}

// calculateConfidence calculates confidence based on sample count and time freshness.
func (q *PeerQuality) calculateConfidence() float64 {
	// Sample factor: need at least 10 samples for statistical significance
	sampleFactor := math.Min(1.0, float64(q.ackSampleCount)/10.0)

	// Time factor: more recent data is more trustworthy (1 minute decay)
	age := q.now().Sub(q.ackUpdated)
	if age < 0 {
		age = 0
	}
	timeFactor := math.Exp(-age.Minutes())

	return math.Min(1.0, sampleFactor*timeFactor)
}

// UpdateACKStats updates the ACK-based passive quality measurements.
// Called by mesh layer when pulling stats from P2P sendState.
func (q *PeerQuality) UpdateACKStats(srtt time.Duration, lossRate float64, jitter time.Duration, sampleCount int) {
	q.UpdateACKStatsWithSample(srtt, srtt, lossRate, jitter, sampleCount)
}

// UpdateACKStatsWithSample updates the measurements and folds the raw RTT
// sample into the routing floor. The floor is a minimum over real samples; an
// EWMA srtt is already smoothed, so folding it biased the queue-free baseline
// upward. lastSample<=0 falls back to srtt (unprobed prior).
func (q *PeerQuality) UpdateACKStatsWithSample(srtt, lastSample time.Duration, lossRate float64, jitter time.Duration, sampleCount int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ackRTT = srtt
	q.ackLossRate = lossRate
	q.ackJitter = jitter
	q.ackSampleCount = sampleCount
	q.ackUpdated = q.now()
	q.ackMeasured = srtt > 0

	floorSample := lastSample
	if floorSample <= 0 {
		floorSample = srtt
	}
	if floorSample > 0 {
		q.foldRTTFloorLocked(floorSample, q.ackUpdated)
	}
	if q.lossSet {
		q.lossEMA += routingLossAlpha * (lossRate - q.lossEMA)
	} else {
		q.lossEMA, q.lossSet = lossRate, true
	}
}

// UpdateCapacityStats stores the p2p layer's directional capacity estimate.
// 0 means unmeasured or expired (idle past the estimator's TTL) and clears the
// estimate. Short lulls keep returning the last peak from p2p, so this does
// not flap on transient idle periods.
func (q *PeerQuality) UpdateCapacityStats(bps uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.capacityBps = bps
}

// CapacityStats returns the measured directional capacity (0 = unmeasured).
func (q *PeerQuality) CapacityStats() uint64 {
	q.mu.RLock()
	defer q.mu.RUnlock()
	return q.capacityBps
}

// quantizeCapacity rounds to 2 significant digits, the same stability rule as
// quantizeLinkCost: measurement noise maps to the same bucket and does not
// bump the LSA version.
func quantizeCapacity(bps uint64) uint64 {
	if bps == 0 {
		return 0
	}
	f := float64(bps)
	step := math.Pow(10, math.Floor(math.Log10(f))-1)
	q := uint64(math.Round(f/step) * step)
	if q == 0 {
		q = 1
	}
	return q
}

// capacityAdvertiseDeadband is the minimum relative move of the quantized
// capacity required before the origin re-advertises it (mirrors the 15% cost
// deadband; capacity is noisier, so 25%).
const capacityAdvertiseDeadband = 0.25

// AdvertisedCapacity quantizes the measured capacity and applies the 25%
// advertising deadband around the currently advertised value. hasData=false
// collapses to the last advertised value (an idle link keeps its estimate).
func (q *PeerQuality) AdvertisedCapacity(raw uint64, hasData bool) (uint64, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !hasData || raw == 0 {
		return q.advCapacityBps, q.advCapacitySet
	}
	qc := quantizeCapacity(raw)
	if !q.advCapacitySet {
		q.advCapacityBps, q.advCapacitySet = qc, true
		return qc, true
	}
	delta := math.Abs(float64(qc) - float64(q.advCapacityBps))
	if delta >= float64(q.advCapacityBps)*capacityAdvertiseDeadband {
		q.advCapacityBps = qc
	}
	return q.advCapacityBps, true
}

// UpdateEgressStats stores the p2p-layer egress health for this link (Phase B).
func (q *PeerQuality) UpdateEgressStats(dropRate, sojournMs float64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.dropRate = dropRate
	q.sojournMs = sojournMs
}

// EgressStats returns the locally-observed egress health (Phase B).
func (q *PeerQuality) EgressStats() (dropRate, sojournMs float64) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	return q.dropRate, q.sojournMs
}

// UpdateCarrierStats folds cumulative TCP segment/retransmission counters into
// a per-interval retransmission rate. Counter regressions (socket replaced)
// restart the window instead of producing a bogus rate.
func (q *PeerQuality) UpdateCarrierStats(segs, retrans uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.tcpHave && segs >= q.tcpSegs && retrans >= q.tcpRetrans {
		ds := segs - q.tcpSegs
		dr := retrans - q.tcpRetrans
		if ds > 0 {
			r := float64(dr) / float64(ds)
			if r > 1 {
				r = 1
			}
			if q.tcpRate == 0 {
				q.tcpRate = r
			} else {
				// EWMA: the routing cost must not flap on one 10s sample.
				q.tcpRate = 0.7*q.tcpRate + 0.3*r
			}
		}
	}
	q.tcpSegs, q.tcpRetrans, q.tcpHave = segs, retrans, true
}

// RetransRate returns the carrier TCP retransmission rate and whether it has
// ever been sampled (ok=false on platforms without TCP_INFO).
func (q *PeerQuality) RetransRate() (float64, bool) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	return q.tcpRate, q.tcpHave
}

// LastACKUpdate returns the time of the last ACK-based stats update.
func (q *PeerQuality) LastACKUpdate() time.Time {
	q.mu.RLock()
	defer q.mu.RUnlock()
	return q.ackUpdated
}

// IsStale returns true if the stats are older than the given TTL.
func (q *PeerQuality) IsStale(ttl time.Duration) bool {
	q.mu.RLock()
	defer q.mu.RUnlock()
	return time.Since(q.ackUpdated) > ttl
}

// Reset restores the unprobed-link prior (same state as a fresh tracker).
func (q *PeerQuality) Reset() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.resetToPrior()
}

// PeerQualityTracker manages quality tracking for all peers.
// Supports per-link tracking: each (nodeID, localSeq) pair has its own quality metrics.
type PeerQualityTracker struct {
	mu    sync.RWMutex
	peers map[string]*PeerQuality // key: "nodeID:localSeq" -> quality
}

// NewPeerQualityTracker creates a new tracker.
func NewPeerQualityTracker() *PeerQualityTracker {
	return &PeerQualityTracker{
		peers: make(map[string]*PeerQuality),
	}
}

// makeKey creates a composite key for per-link tracking.
func makeKey(nodeID string, localSeq uint16) string {
	return fmt.Sprintf("%s:%d", nodeID, localSeq)
}

// Get returns the quality tracker for a specific link, creating if needed.
func (t *PeerQualityTracker) Get(nodeID string, localSeq uint16) *PeerQuality {
	t.mu.Lock()
	defer t.mu.Unlock()

	key := makeKey(nodeID, localSeq)
	if q, ok := t.peers[key]; ok {
		return q
	}
	q := NewPeerQuality()
	t.peers[key] = q
	return q
}

// Remove removes a specific link from tracking.
func (t *PeerQualityTracker) Remove(nodeID string, localSeq uint16) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.peers, makeKey(nodeID, localSeq))
}

// RemoveNode removes all links for a node from tracking.
func (t *PeerQualityTracker) RemoveNode(nodeID string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	prefix := nodeID + ":"
	for key := range t.peers {
		if len(key) > len(prefix) && key[:len(prefix)] == prefix {
			delete(t.peers, key)
		}
	}
}

// GetAll returns a snapshot of all link qualities.
// Returns map[key]*PeerQuality where key is "nodeID:localSeq".
func (t *PeerQualityTracker) GetAll() map[string]*PeerQuality {
	t.mu.RLock()
	defer t.mu.RUnlock()

	result := make(map[string]*PeerQuality, len(t.peers))
	for k, v := range t.peers {
		result[k] = v
	}
	return result
}

// GetNodeLinks returns all links for a specific node.
func (t *PeerQualityTracker) GetNodeLinks(nodeID string) map[string]*PeerQuality {
	t.mu.RLock()
	defer t.mu.RUnlock()

	result := make(map[string]*PeerQuality)
	prefix := nodeID + ":"
	for key, q := range t.peers {
		if len(key) > len(prefix) && key[:len(prefix)] == prefix {
			localSeqStr := key[len(prefix):]
			result[localSeqStr] = q
		}
	}
	return result
}
