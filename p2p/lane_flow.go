package p2p

import (
	"encoding/binary"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"phaethon/frame"
	"phaethon/mesh"
	"phaethon/util"
)

// Lane flow accounting (docs/plans/mesh-control-isolation-inflight-cap.md §3):
// the sender counts payload bytes written per lane, the receiver counts
// payload bytes read per lane and reports the cumulative count back with
// FrameLaneAck. tx − ackedRx is the backlog sitting outside this process
// (carrier buffers, proxies, network).

const (
	laneAckInterval  = 50 * time.Millisecond
	laneRTTSampleGap = 10 * time.Millisecond
	laneRTTRingCap   = 256
	laneRateWindow   = 200 * time.Millisecond
	// lanePaceRateSamples sizes the windowed max the leg pacer consumes:
	// 10 × 200ms ≈ 2s. A max filter keeps a pacer from ratcheting itself down
	// (its own output would otherwise become the next "measurement") while
	// still draining after a real capacity drop.
	lanePaceRateSamples = 10
	laneMinRTTBucket    = time.Minute
	laneMinRTTBuckets   = 10
	laneDiagInterval    = 5 * time.Second
	laneDiagInflight    = 64 << 10
	laneDiagRTT         = 500 * time.Millisecond
	laneAckEntrySize    = 12
	laneAckMaxEntries   = 64
	laneIDPrimary       = uint32(0)
	// laneIDUDPLeg reserves one ack entry for the UDP leg itself. The leg
	// bypasses stripe lane splitting (data writes go straight to writeLeg), so
	// its delivery rate needs its own accounting. Peers that do not know the ID
	// ignore it (flowByID returns nil), which keeps the rate at zero and the
	// leg pacer parked — the pre-pacing behaviour.
	laneIDUDPLeg       = ^uint32(0)
	laneAckFrameType   = frame.FrameLaneAck
	laneGaugeFrameType = frame.FrameLaneGauge
)

// In-flight cap tunables (§3.3 LEDBAT-like, delay-driven).
const (
	laneCapInitial        = 256 << 10 // 256KB starting cap
	laneCapMin            = 64 << 10  // never throttle below this
	laneCapMax            = 8 << 20   // never exceed this
	laneQDTarget          = 200 * time.Millisecond
	laneCapAdjustInterval = 200 * time.Millisecond
	laneNegQDResetRounds  = 25 // 25 × 200ms = 5s of persistent negative qd → rebuild minRTT baseline
	laneStallTimeout      = 10 * time.Second
)

type laneTxSample struct {
	at time.Time
	tx uint64
}

type laneFlow struct {
	tx       atomic.Uint64 // payload bytes written on this lane
	txFrames atomic.Uint64 // frames written on this lane (capacity offer gate)
	rx       atomic.Uint64 // payload bytes read on this lane

	mu          sync.Mutex
	acked       uint64 // peer-reported rx
	gated       bool   // at least one ack seen: the peer supports LaneAck
	samples     [laneRTTRingCap]laneTxSample
	head, n     int
	lastSample  time.Time
	srtt        time.Duration
	lastRTT     time.Duration
	minBuckets  [laneMinRTTBuckets]time.Duration
	minBucketAt time.Time
	rate        float64 // bytes/s delivered (max-biased EMA)
	rateAcked   uint64
	rateAt      time.Time
	paceRing    [lanePaceRateSamples]float64
	paceHead    int
	paceN       int
	lastAckAt   time.Time
	rxReported  uint64 // receiver side: last rx sent in an ack

	// In-flight cap (§3 B2). capVal is mu-guarded: adjustCap writes it from
	// flowLoop, gateState reads it from peerWriteLoop.
	capVal          int64
	lastAdjustAt    time.Time
	lastAdjustAcked uint64 // acked at the previous adjust (demand signal)
	negQDRounds     int
	ackedAdvancedAt time.Time // last time ackedRx actually advanced
	stallWarnedAt   time.Time
	lastCapLogAt    time.Time // PHAETHON_LANE_DIAG throttle
}

// laneCapLegacyGrowth restores the pre-fix growth rule (inflight ≥ cap/2 at
// sample time) for A/B testing via PHAETHON_LANE_CAP_LEGACY=1.
func laneCapLegacyGrowth() bool {
	return strings.TrimSpace(os.Getenv("PHAETHON_LANE_CAP_LEGACY")) == "1"
}

// laneCapDiagEnabled emits a per-second [LANE-CAP] line for cap tracing.
func laneCapDiagEnabled() bool {
	return strings.TrimSpace(os.Getenv("PHAETHON_LANE_DIAG")) == "1"
}

func (f *laneFlow) onSent(n, frames int, now time.Time) {
	tx := f.tx.Add(uint64(n))
	if frames > 0 {
		f.txFrames.Add(uint64(frames))
	}
	f.mu.Lock()
	if now.Sub(f.lastSample) >= laneRTTSampleGap && f.n < laneRTTRingCap {
		f.samples[(f.head+f.n)%laneRTTRingCap] = laneTxSample{at: now, tx: tx}
		f.n++
		f.lastSample = now
	}
	f.mu.Unlock()
}

func (f *laneFlow) onRecv(n int) { f.rx.Add(uint64(n)) }

// ackedCount returns the peer-reported cumulative delivered bytes.
func (f *laneFlow) ackedCount() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.acked
}

// onAck folds one peer-reported cumulative rx count into the flow.
func (f *laneFlow) onAck(rx uint64, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if tx := f.tx.Load(); rx > tx {
		rx = tx
	}
	if rx < f.acked {
		return
	}
	if rx > f.acked {
		f.ackedAdvancedAt = now
	}
	f.acked = rx
	f.gated = true
	f.lastAckAt = now
	var rtt time.Duration
	for f.n > 0 && f.samples[f.head].tx <= rx {
		rtt = now.Sub(f.samples[f.head].at)
		f.head = (f.head + 1) % laneRTTRingCap
		f.n--
	}
	if rtt > 0 {
		f.lastRTT = rtt
		if f.srtt == 0 {
			f.srtt = rtt
		} else {
			f.srtt += (rtt - f.srtt) / 8
		}
		f.foldMinRTTLocked(rtt, now)
	}
	if f.rateAt.IsZero() {
		f.rateAt, f.rateAcked = now, rx
	} else if dt := now.Sub(f.rateAt); dt >= laneRateWindow {
		// Only intervals that actually delivered bytes are capacity samples.
		// rx == rateAcked means the lane was app-limited (no data in flight) or
		// ACK-stalled (data in flight but the peer's delivery did not advance).
		// Folding that zero into the EMA/pace ring lets a stall walk the leg
		// pacer down to a few KB/s and keeps it there long after delivery
		// resumes; keep the last real delivery rate instead.
		if rx > f.rateAcked {
			s := float64(rx-f.rateAcked) / dt.Seconds()
			if s >= f.rate {
				f.rate = s
			} else {
				f.rate += 0.25 * (s - f.rate)
			}
			f.paceRing[f.paceHead] = s
			f.paceHead = (f.paceHead + 1) % lanePaceRateSamples
			if f.paceN < lanePaceRateSamples {
				f.paceN++
			}
		}
		f.rateAt, f.rateAcked = now, rx
	}
}

// paceRateLocked is the windowed max of delivery-rate samples. It is the rate
// fed to the async leg pacer: pacing at a max filter is stable (delivering at
// the estimate reproduces the estimate) where pacing at a decaying EMA would
// walk itself down.
func (f *laneFlow) paceRateLocked() float64 {
	m := 0.0
	for i := 0; i < f.paceN; i++ {
		if v := f.paceRing[i]; v > m {
			m = v
		}
	}
	return m
}

// foldMinRTTLocked keeps per-minute RTT minima over the last 10 minutes
// (LEDBAT base-delay history).
func (f *laneFlow) foldMinRTTLocked(rtt time.Duration, now time.Time) {
	if f.minBucketAt.IsZero() || now.Sub(f.minBucketAt) >= laneMinRTTBucket {
		copy(f.minBuckets[1:], f.minBuckets[:laneMinRTTBuckets-1])
		f.minBuckets[0] = rtt
		f.minBucketAt = now
		return
	}
	if rtt < f.minBuckets[0] {
		f.minBuckets[0] = rtt
	}
}

func (f *laneFlow) minRTTLocked() time.Duration {
	var m time.Duration
	for _, b := range f.minBuckets {
		if b > 0 && (m == 0 || b < m) {
			m = b
		}
	}
	return m
}

// inflight returns tx − ackedRx and whether the peer acks this lane.
func (f *laneFlow) inflight() (int64, bool) {
	tx := f.tx.Load()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.gated {
		return 0, false
	}
	return int64(tx - f.acked), true
}

// --- in-flight cap (§3.3 LEDBAT-like, delay-driven) ---

// adjustCap recomputes the in-flight cap from the queueing delay:
//
//	qd = srtt − minRTT(10min)          // clamped ≥ 0
//	qd > target       → cap ×= max(0.5, target/qd)   // congested: shrink
//	qd < target/2 and acked advanced → cap ×= 1.25  // healthy + demand: grow
//
// The growth signal is "peer acked new bytes during this interval" rather
// than the instantaneous inflight, because a healthy low-RTT path drains
// below cap/2 between acks and would otherwise never grow (cap pinned at
// laneCapInitial → single-stream throughput stuck near cap/50ms).
// PHAETHON_LANE_CAP_LEGACY=1 restores the old inflight-based rule.
//
// qd < 0 (srtt below the polluted baseline after the gate takes effect) is
// clamped to 0 and never accelerates; persistent negative qd rebuilds the
// minRTT baseline from current samples (§3.3 负 qd 防护).
func (f *laneFlow) adjustCap(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.gated {
		return
	}
	if !f.lastAdjustAt.IsZero() && now.Sub(f.lastAdjustAt) < laneCapAdjustInterval {
		return
	}
	minRTT := f.minRTTLocked()
	if minRTT <= 0 || f.srtt <= 0 {
		return
	}
	neg := f.srtt < minRTT
	qd := f.srtt - minRTT
	if qd < 0 {
		qd = 0
	}
	cap := f.capVal
	if cap == 0 {
		cap = laneCapInitial
	}
	inflight := int64(f.tx.Load()) - int64(f.acked)
	// demand = the peer acknowledged new bytes since the previous adjust.
	// Unlike instantaneous inflight this stays true on a healthy path even
	// when acks arrive faster than the 200ms sampling interval, so the cap
	// is not pinned at laneCapInitial (the old rule needed inflight ≥ cap/2
	// exactly at sample time, which a low-RTT link almost never shows).
	demand := f.acked > f.lastAdjustAcked
	f.lastAdjustAcked = f.acked
	switch {
	case qd > laneQDTarget:
		scale := float64(laneQDTarget) / float64(qd)
		if scale < 0.5 {
			scale = 0.5
		}
		cap = int64(float64(cap) * scale)
	case !neg && qd < laneQDTarget/2 && demand:
		if laneCapLegacyGrowth() {
			if inflight >= cap/2 {
				cap += cap / 4
			}
		} else {
			cap += cap / 4
		}
	}
	if cap < laneCapMin {
		cap = laneCapMin
	}
	if cap > laneCapMax {
		cap = laneCapMax
	}
	f.capVal = cap
	f.lastAdjustAt = now

	if laneCapDiagEnabled() && now.Sub(f.lastCapLogAt) >= time.Second {
		f.lastCapLogAt = now
		util.LogModuleInfo("p2p", "[LANE-CAP] cap=%dKB inflight=%dKB srtt=%v minRTT=%v qd=%v demand=%v tx=%d acked=%d",
			cap>>10, inflight>>10, f.srtt.Round(time.Millisecond), minRTT.Round(time.Millisecond),
			qd.Round(time.Millisecond), demand, f.tx.Load(), f.acked)
	}

	if neg {
		if f.negQDRounds++; f.negQDRounds >= laneNegQDResetRounds {
			for i := range f.minBuckets {
				f.minBuckets[i] = 0
			}
			f.minBuckets[0] = f.srtt
			f.minBucketAt = now
			f.negQDRounds = 0
		}
	} else {
		f.negQDRounds = 0
	}
}

// gateState returns (cap, inflight, gated): the write gate is active only
// once the peer has acked at least once (gated).
func (f *laneFlow) gateState() (int64, int64, bool) {
	tx := f.tx.Load()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.gated {
		return 0, 0, false
	}
	cap := f.capVal
	if cap == 0 {
		cap = laneCapInitial
	}
	return cap, int64(tx - f.acked), true
}

func (f *laneFlow) isGated() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gated
}

// stallCheck is the §3.3 stall guard: acks keep arriving but ackedRx no
// longer advances while data is still in flight — the gated bytes are not
// reaching the peer, so holding the gate would wedge the session. Disengage
// gating for this flow (a later ack re-engages it) and warn once.
// A slow-but-healthy link keeps ackedRx advancing (rx is re-reported on
// every change), so it never trips here.
func (f *laneFlow) stallCheck(now time.Time, laneID uint32, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.gated || f.ackedAdvancedAt.IsZero() || !f.stallWarnedAt.IsZero() {
		return
	}
	if int64(f.tx.Load()-f.acked) <= 0 {
		return
	}
	if now.Sub(f.ackedAdvancedAt) < laneStallTimeout {
		return
	}
	f.stallWarnedAt = now
	f.gated = false
	util.LogModuleWarn("p2p", "[LANE-STALLED] %s lane=%d inflight=%dKB ackedRx frozen %v, gate disengaged",
		name, laneID, int64(f.tx.Load()-f.acked)>>10, now.Sub(f.ackedAdvancedAt).Round(time.Second))
}

type laneFlowSnapshot struct {
	tx, inflight          int64
	cap                   int64
	gated                 bool
	srtt, lastRTT, minRTT time.Duration
	rate                  float64
	paceRate              float64
}

func (f *laneFlow) snapshot() laneFlowSnapshot {
	tx := f.tx.Load()
	f.mu.Lock()
	defer f.mu.Unlock()
	s := laneFlowSnapshot{
		tx: int64(tx), gated: f.gated, srtt: f.srtt, lastRTT: f.lastRTT,
		minRTT: f.minRTTLocked(), rate: f.rate, paceRate: f.paceRateLocked(),
	}
	if f.gated {
		s.inflight = int64(tx - f.acked)
		s.cap = f.capVal
		if s.cap == 0 {
			s.cap = laneCapInitial
		}
	}
	return s
}

// --- wire format ---

type laneAckEntry struct {
	laneID uint32
	rx     uint64
}

func encodeLaneAck(entries []laneAckEntry) []byte {
	b := make([]byte, 0, len(entries)*laneAckEntrySize)
	for _, e := range entries {
		b = binary.BigEndian.AppendUint32(b, e.laneID)
		b = binary.BigEndian.AppendUint64(b, e.rx)
	}
	return b
}

func decodeLaneAck(p []byte) []laneAckEntry {
	n := len(p) / laneAckEntrySize
	out := make([]laneAckEntry, 0, n)
	for i := 0; i < n; i++ {
		o := i * laneAckEntrySize
		out = append(out, laneAckEntry{
			laneID: binary.BigEndian.Uint32(p[o:]),
			rx:     binary.BigEndian.Uint64(p[o+4:]),
		})
	}
	return out
}

// --- stripe integration ---

// handleLaneAck processes a FrameLaneAck read on the primary lane: a
// non-empty payload carries our lanes' cumulative rx (§3.2 — the B1 empty
// payload request semantics is abolished; wantTx is declared via gossip).
func (t *stripeTransport) handleLaneAck(payload []byte) {
	if len(payload) == 0 {
		return
	}
	now := time.Now()
	for _, e := range decodeLaneAck(payload) {
		if f := t.flowByID(e.laneID); f != nil {
			f.onAck(e.rx, now)
		}
	}
	t.notifyCredit()
}

// handleLaneGauge processes a FrameLaneGauge urgent announcement: one byte,
// our congestion gauge scaled to 0-255 (§3.2). The periodic fallback rides
// gossip (WantGauge declaration); this frame is the threshold-crossing alert.
func (t *stripeTransport) handleLaneGauge(payload []byte) {
	if len(payload) != 1 {
		return
	}
	t.peerGauge.Store(int32(payload[0]))
}

func (t *stripeTransport) flowByID(id uint32) *laneFlow {
	if id == laneIDPrimary {
		return &t.primaryFlow
	}
	if id == laneIDUDPLeg {
		return &t.legFlow
	}
	for _, l := range t.snapshotLanes() {
		if l.id == id {
			return &l.flow
		}
	}
	return nil
}

// legSent/legRecv meter UDP leg payload bytes into the leg flow. The leg's
// writes bypass the stripe lane queues, so these are the only tx/rx feeds it
// gets; the peer's LaneAck for laneIDUDPLeg closes the loop.
func (t *stripeTransport) legSent(n int) { t.legFlow.onSent(n, 1, time.Now()) }
func (t *stripeTransport) legRecv(n int) { t.legFlow.onRecv(n) }

// requestLaneAcks is gone (§3.2 终审): the empty-payload trigger was a
// handshake; capability/want declarations now ride gossip (LaneAck/WantTx),
// and ackRequested is set from the peer's gossip WantTx declaration via
// onPeerLaneGossip.

// flowLoop sends lane acks while the peer asked for them, adjusts each
// lane's in-flight cap, checks the stall guard, and logs backlog diagnostics.
func (t *stripeTransport) flowLoop() {
	tick := time.NewTicker(laneAckInterval)
	defer tick.Stop()
	lastDiag := time.Now()
	for {
		select {
		case <-t.closed:
			return
		case now := <-tick.C:
			if t.ackRequested.Load() && t.cfg.sendControl != nil {
				t.sendLaneAcks()
			}
			t.primaryFlow.adjustCap(now)
			t.primaryFlow.stallCheck(now, laneIDPrimary, t.cfg.name)
			lanes := t.snapshotLanes()
			for _, l := range lanes {
				l.flow.adjustCap(now)
				l.flow.stallCheck(now, l.id, t.cfg.name)
			}
			t.notifyCredit()
			t.observeLink(now)
			if t.cfg.onRate != nil {
				t.cfg.onRate(t.primaryFlow.snapshot().rate)
			}
			if now.Sub(lastDiag) >= laneDiagInterval {
				lastDiag = now
				t.logLaneDiag()
			}
		}
	}
}

func (t *stripeTransport) sendLaneAcks() {
	var entries []laneAckEntry
	add := func(id uint32, f *laneFlow) {
		rx := f.rx.Load()
		f.mu.Lock()
		changed := rx != f.rxReported
		f.rxReported = rx
		f.mu.Unlock()
		if changed && len(entries) < laneAckMaxEntries {
			entries = append(entries, laneAckEntry{laneID: id, rx: rx})
		}
	}
	add(laneIDPrimary, &t.primaryFlow)
	add(laneIDUDPLeg, &t.legFlow)
	for _, l := range t.snapshotLanes() {
		add(l.id, &l.flow)
	}
	if len(entries) == 0 {
		return
	}
	if err := t.cfg.sendControl(laneAckFrameType, encodeLaneAck(entries)); err != nil {
		util.LogModuleDebug("p2p", "[LANE-ACK] ack send failed: %v", err)
	}
}

func (t *stripeTransport) logLaneDiag() {
	log := func(id uint32, f *laneFlow, prevTx *int64) {
		s := f.snapshot()
		moved := s.tx != *prevTx
		*prevTx = s.tx
		if !s.gated || !moved || (s.inflight < laneDiagInflight && s.lastRTT < laneDiagRTT) {
			return
		}
		util.LogModuleInfo("p2p", "[LANE-INFLIGHT] %s lane=%d inflight=%dKB cap=%dKB rtt=%v srtt=%v minRTT=%v rate=%.1fKB/s",
			t.cfg.name, id, s.inflight>>10, s.cap>>10, s.lastRTT.Round(time.Millisecond), s.srtt.Round(time.Millisecond),
			s.minRTT.Round(time.Millisecond), s.rate/1024)
	}
	log(laneIDPrimary, &t.primaryFlow, &t.diagPrimaryTx)
	for _, l := range t.snapshotLanes() {
		log(l.id, &l.flow, &l.diagTx)
	}
}

// --- write gate (§3.4) ---

// writeCredit is the session-level data credit peerWriteLoop gates on:
// Σ lane caps − Σ lane inflights over gated lanes. math.MaxInt64 when no
// lane is gated yet (peer never acked / doesn't support LaneAck) — the gate
// stays open and behavior matches the pre-B2 era.
func (t *stripeTransport) writeCredit() int64 {
	return t.writeCreditFor(t.snapshotLanes())
}

// writeCreditFor is writeCredit over a caller-supplied lane snapshot, so the
// telemetry tick can share one snapshot between the counter sum and the
// backlog signal.
func (t *stripeTransport) writeCreditFor(lanes []*stripeLane) int64 {
	var credit int64
	any := false
	consider := func(f *laneFlow) {
		cap, inflight, gated := f.gateState()
		if !gated {
			return
		}
		if !any {
			any = true
			credit = 0
		}
		credit += cap - inflight
	}
	consider(&t.primaryFlow)
	for _, l := range lanes {
		consider(&l.flow)
	}
	if !any {
		return math.MaxInt64
	}
	return credit
}

// notifyCredit wakes the peerWriteLoop to re-check its credit after an ack
// or a cap adjustment.
func (t *stripeTransport) notifyCredit() {
	if t.cfg.onCredit != nil {
		t.cfg.onCredit()
	}
}

// --- peer telemetry via gossip (§3.2) ---

// onPeerLaneGossip folds the peer's LaneAck gossip fields into this
// transport: the WantTx declaration arms our rx reporting (no negotiation
// handshake — the declaration IS the negotiation), LaneRx entries fold into
// the per-lane flows through the same onAck path as FrameLaneAck, Gauge is
// the peer's congestion telemetry (§2.6, consumed by the A-phase lane
// controller).
func (t *stripeTransport) onPeerLaneGossip(wantTx, wantGauge bool, rx []laneAckEntry, gauge int) {
	if wantTx && !t.ackRequested.Swap(true) {
		util.LogModuleInfo("p2p", "[LANE-ACK] %s peer wants lane rx reports (gossip wantTx)", t.cfg.name)
	}
	t.peerWantsTx.Store(wantTx)
	t.peerWantsGauge.Store(wantGauge)
	if gauge > 0 {
		t.peerGauge.Store(int32(gauge))
	}
	now := time.Now()
	for _, e := range rx {
		if f := t.flowByID(e.laneID); f != nil {
			f.onAck(e.rx, now)
		}
	}
	t.notifyCredit()
}

// laneGossipFields builds this link's per-peer gossip injection (same
// contract as GossipFields): declarations always; rx reports only when the
// peer asked (WantTx), gauge only when it asked (WantGauge).
func (t *stripeTransport) laneGossipFields() (capable, wantTx, wantGauge bool, rx []mesh.GossipLaneRx, gauge int) {
	if t.cfg.sendControl == nil {
		return false, false, false, nil, 0
	}
	wantTx, wantGauge = true, true
	if t.peerWantsTx.Load() {
		add := func(id uint32, f *laneFlow) {
			if v := f.rx.Load(); v > 0 && len(rx) < laneAckMaxEntries {
				rx = append(rx, mesh.GossipLaneRx{ID: id, Rx: v})
			}
		}
		add(laneIDPrimary, &t.primaryFlow)
		add(laneIDUDPLeg, &t.legFlow)
		for _, l := range t.snapshotLanes() {
			add(l.id, &l.flow)
		}
	}
	if t.peerWantsGauge.Load() {
		t.ctrlMu.Lock()
		gauge = int(t.gauge * 255)
		t.ctrlMu.Unlock()
		if gauge > 255 {
			gauge = 255
		}
	}
	return true, wantTx, wantGauge, rx, gauge
}

// announceGaugeLocked sends an urgent FrameLaneGauge when the gauge crosses
// the high watermark in either direction (§3.2). Must be called with ctrlMu
// held (gauge just recomputed).
func (t *stripeTransport) announceGaugeLocked() {
	if t.cfg.sendControl == nil {
		return
	}
	prev := t.gaugeSent
	cur := t.gauge
	crossed := (prev < stripeGaugeHighWatermark && cur >= stripeGaugeHighWatermark) ||
		(prev >= stripeGaugeHighWatermark && cur < stripeGaugeHighWatermark)
	// While high, retry once per second. The first crossing can race the
	// peer's gossip handshake (a cold start crosses high within a second of
	// the first bulk frame), and a lost urgent frame used to leave the add-lane
	// signal waiting for the next low→high edge (~11s observed).
	highRetry := cur >= stripeGaugeHighWatermark && time.Since(t.gaugeSentAt) >= time.Second
	if !crossed && !highRetry {
		return
	}
	t.gaugeSent = cur
	t.gaugeSentAt = time.Now()
	g := byte(cur * 255)
	if err := t.cfg.sendControl(laneGaugeFrameType, []byte{g}); err != nil {
		util.LogModuleDebug("p2p", "[LANE-GAUGE] %s announce failed: %v", t.cfg.name, err)
	}
}
