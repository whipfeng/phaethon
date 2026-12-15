package p2p

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"phaethon/frame"
	"phaethon/util"
)

// stripeTransport overlays dynamic extra data lanes (stripes) on the primary
// proxy connection within a single P2P session
// (docs/plans/mesh-multilink-stripe-design.md §5). It presents one
// FrameTransport to the peer layer — lanes are invisible to routing, gossip
// and DRR; splitting happens inside SendBatch, fan-in inside Recv.
//
// Write path (§5.3): only FrameMeshPacket frames are split, by inner-5-tuple
// hash across {primary ∪ dynamic lanes}; control/DNS frames always ride the
// primary lane. Each lane owns an outbound queue drained by a dedicated
// writer goroutine, so one wedged lane cannot backpressure the dispatcher
// (and through it the single peerWriteLoop) while other lanes are idle. A
// full or dead lane falls back to the primary lane — never a drop on a TCP leg.
//
// Read path (§5.5): the primary and every lane pump into shared ctrl/data
// channels with control priority preserved (udp_leg_transport pattern). A
// control/gossip frame arriving on a lane is a protocol error: warn + drop.
// LinkPing/LinkPong on a lane are consumed by the lane's own probe machinery
// (§2.1): pings get an immediate pong on the same lane, pongs match
// outstanding probes and are never surfaced to the session.
//
// Dynamic controller (§2, tasks 2.x): the active side watches an EMA of the
// primary lane's send sojourn against its own sliding-min baseline — a
// dimensionless gauge in [0,1] (§5.4 self-normalized, BBR RTprop shape; no
// absolute ms threshold crosses environments). Sustained congestion
// (≥0.7 for 30s, ≥10s since the last add, <4 lanes, UDP leg not
// routing) dials one more lane; 5 minutes below the watermark drops the
// newest lane. A UDP leg in Active state suppresses adds and lets existing
// lanes age out naturally. Every add/remove is recorded verbatim in a ring
// buffer (task 2.5).
//
// Lifecycle (§5.6): lanes are data legs of the session — Close() tears down
// all of them; a single dead lane is removed (flows rehash on the next
// SendBatch) and never kills the session.

const stripeLaneQueueDepth = 256 // outbound batches per lane

// stripeDataDispatchDepth bounds inbound data frames handed from the carrier
// read loop to the session consumer. It was 64, which tail-dropped bursts
// during multi-hop bulk transfers; the inner TCP saw the loss as RTOs and
// occasionally reset the connection. 2048 frames (~2.8MB at 1.4KB/frame)
// absorbs carrier bursts without blocking the read loop.
const stripeDataDispatchDepth = 2048

// Primary carrier writer queues. The primary write used to run inline on the
// single peer write loop: one primary loss-recovery stall froze frames already
// handed to healthy lanes (cold-start 1.4s interactive spikes). Control is
// bounded but never dropped; data tail-drops when full (inner TCP retransmits).
const (
	// 32 batches (~BDP at 8-10MB/s with a ~20-30ms path). Deeper queues mask
	// congestion and delay the clear signal (the controller test drains 60ms
	// per batch). Primary tail-drops are now counted in totalDataDrops so the
	// lane controller reacts by adding lanes instead of silently retransmitting.
	primaryDataDepth = 32
	primaryCtrlDepth = 256 // queued primary control frames
)

// stripeAffinityCap bounds the per-flow lane affinity table; when exceeded
// the table is reset wholesale (flows re-resolve on next send, §3.6).
const stripeAffinityCap = 65536

// Tunables of the dynamic controller. Package-level vars (not consts) so
// tests can shorten the windows. All congestion quantities are
// dimensionless ratios against a sliding-min baseline (§5.4 self-normalized
// BBR shape) — no absolute time/money scales of the environment live here.
var (
	stripeCtrlTick           = 1 * time.Second        // controller decision period
	stripeLowatTick          = 200 * time.Millisecond // kernel backlog tuning period
	stripeProbeInterval      = 2 * time.Second        // per-lane probe ping period
	stripeProbeTimeout       = 5 * time.Second        // outstanding probe expiry (loss)
	stripeGaugeEMAAlpha      = 0.3                    // sojourn EMA blend factor
	stripeGaugeDecayPerTick  = 0.5                    // idle EMA pull-back rate per tick
	stripeGaugeIdleDecay     = 5 * time.Second        // no sample this long → pull-back starts
	stripeGaugeHighWatermark = 0.7                    // congestion threshold
	stripeAddSustain         = 30 * time.Second       // ≥watermark this long → add
	stripeAddInterval        = 10 * time.Second       // minimum spacing between adds
	stripePeerAddSustain     = 1 * time.Second        // peer-reported congestion → add
	stripePeerAddInterval    = 1 * time.Second        // spacing for peer-triggered adds
	stripeAffinityIdleTTL    = 30 * time.Second       // drop lane pins of flows idle this long
	stripeAffinitySweep      = 10 * time.Second       // affinity janitor period
	stripeLowatWarmup        = 15 * time.Second       // hold the creation window at data start
	stripeColdDataWindow     = 30 * time.Second       // keep data off the primary this long after first data
	stripePeerMaxLanes       = 2                      // fan-out cap for peer-triggered adds
	stripeClearSustain       = 5 * time.Minute        // <watermark this long → remove
	stripeMaxLanes           = 8                      // cap on dynamic lanes (D11)
	stripeEventRingCap       = 32                     // controller event ring buffer
	stripeBaselineWindow     = 10 * time.Second       // sliding-min window for sojourn baseline
	stripeBaselineFloor      = time.Millisecond       // noise floor for near-zero baselines
	stripeCongestMargin      = 1.0                    // gauge 1.0 at sojourn = baseline × (1+margin)
	stripeWeightLossPenalty  = 2.0                    // cost penalty per unit loss rate
	stripeLaneMinProbes      = uint64(8)              // degradation gate: min samples
	stripeLaneBadLoss        = 0.5                    // degradation gate: loss rate
	stripeLaneBadSRTT        = time.Second            // degradation gate: srtt
	stripePinEscapeFloor     = 0.30                   // pin escape: currentWeight below this = degraded
	stripePinEscapeAfter     = 5 * time.Second        // pin escape: degraded this long → flow re-resolves
)

// stripeLaneStallLimit is the max time a lane may go without a probe pong
// before it is removed. 0 means derive from PHAETHON_CARRIER_STALL_MS (×2);
// tests override it directly. A lane whose pongs stop is HOL-blocked in its
// inbound direction (the peer's send side), which the session-level ping guard
// cannot see when the primary/base is healthy; removing it repins its flows.
var stripeLaneStallLimit time.Duration

func laneStallLimit() time.Duration {
	if stripeLaneStallLimit > 0 {
		return stripeLaneStallLimit
	}
	if base := carrierPingStallLimit(); base > 0 {
		return 2 * base
	}
	return 0
}

// stripeConfig wires the dynamic controller. The zero value is a valid
// passive-side wrapper: dialLane nil means "never add lanes", udpActive nil
// means "no UDP leg to defer to".
type stripeConfig struct {
	// dialLane dials one extra lane to the same proxy and performs the
	// StripeAttach handshake, returning the assigned stripeID and the
	// established transport (the wrapper then attachLanes it). Nil on the
	// passive side.
	dialLane func() (uint32, frame.FrameTransport, error)
	// udpActive reports whether the session's UDP leg currently routes data
	// (design §7): while true the controller suppresses adds.
	udpActive func() bool
	// sendControl enqueues a control frame through the peer's control queue.
	// Used by LaneAck/LaneGauge urgent announcements.
	sendControl func(byte, []byte) error
	// onCredit wakes the peer's write loop to re-check its in-flight credit
	// after an ack or a cap adjustment (§3.4). Nil in tests.
	onCredit func()
	// onRate reports the primary flow's measured delivery rate (bytes/s), used
	// by the optional generic pacer below the stripe (experimental; see
	// frame.PacedTransport).
	onRate func(float64)
	// onLegPace installs the UDP leg's pacing rate (bytes/s), derived from the
	// peer-reported delivery of leg bytes (laneIDUDPLeg). The leg is the only
	// async carrier: a kernel TCP carrier paces itself via TSQ.
	onLegPace func(float64)
	// name is the peer identifier for diagnostic logs.
	name string
}

type stripeLaneProbe struct {
	mu           sync.Mutex
	nextSeq      uint32
	outstanding  map[uint32]time.Time
	srtt         time.Duration // EMA of matched pong RTTs (0 = no sample yet)
	srttBase     time.Duration // sliding-min baseline of the lane's own srtt
	srttBaseAt   time.Time     // last time srttBase was (re)established
	lost         uint64        // probes that expired unmatched
	sent         uint64        // probes enqueued
	lastPongAt   time.Time
	firstProbeAt time.Time // first probe send time (fallback for lastPongAt)
}

type stripeLane struct {
	id         uint32 // opaque nonce chosen by the initiator
	transport  frame.FrameTransport
	queue      chan []frame.Frame // drained by the lane writer
	done       chan struct{}
	closeOnce  sync.Once
	probe      stripeLaneProbe
	framesSent atomic.Uint64
	bytesSent  atomic.Uint64
	flow       laneFlow     // in-flight accounting for this lane
	diagTx     int64        // previous tx snapshot for diag logging
	pinned     atomic.Int32 // flows currently pinned to this lane via affinity
	// warm marks a pre-created carrier (warmLanes). Warm lanes are deliberate
	// and exempt from the idle age-out in controllerTick: removing them only
	// for the warm loop to re-add a tick later is a reconnect + affinity-drop
	// churn loop (observed with WS stream carriers, 2026-11-23).
	warm bool
}

func (l *stripeLane) close() {
	l.closeOnce.Do(func() { close(l.done) })
}

// affinityPin is one flow's sticky carrier binding plus the last time the flow
// sent. The janitor expires idle pins so per-carrier pinned counts never drift
// upward across short-lived flows (which would disable the idle-carrier spread).
type affinityPin struct {
	lane *stripeLane // nil = primary carrier
	seen int64       // unix nano of the last frame
	// degradedSince stamps sustained degradation of the pinned lane for the
	// pin-health escape (0 = healthy): the first frame observing currentWeight
	// < stripePinEscapeFloor writes it, and after stripePinEscapeAfter the pin
	// is dropped so the flow re-resolves. Weight recovery clears it.
	degradedSince int64
}

type stripeTransport struct {
	mu    sync.Mutex
	base  frame.FrameTransport // primary lane, owns the session
	lanes []*stripeLane        // dynamic extra data lanes
	salt  uint32               // own flow-hash salt, independent of DRR's
	cfg   stripeConfig

	// affinity is the per-flow sticky lane pin (mesh-per-flow-ordering §3.6):
	// a flow's first splittable frame resolves a lane (weighted rendezvous)
	// and the binding is cached here. Weight drift must NOT re-map live
	// flows — rendezvous scores multiplied by drifting probe weights made
	// flows flip-flop across parallel channels and reordered inner TCP.
	// The table is dropped wholesale on lane add/remove (accepted transient,
	// same stance as §3.3 route pinning), and a janitor removes entries whose
	// flow has been idle for stripeAffinityIdleTTL so pinned counts keep
	// reflecting live flows (bulk vs interactive spreading on a later run).
	affinity map[uint32]affinityPin
	// primaryPinned counts flows pinned to the primary carrier (nil affinity).
	// Together with stripeLane.pinned it lets a miss prefer an idle carrier:
	// the first flows (bulk vs interactive) then land on different TCP streams
	// instead of sharing one FIFO where a loss-recovery stall HOL-blocks both.
	primaryPinned atomic.Int32

	ctrlMu            sync.Mutex // controller state (gauge + windows + events)
	sojournEMA        float64    // primary-lane sojourn EMA in ms
	sojournSamples    uint64     // samples folded into sojournEMA
	baseline          float64    // sliding-min sojourn baseline in ms (0 = none yet)
	baselineAt        time.Time  // last time baseline was (re)established
	rebaselinePending bool       // persistent-congestion escape armed (§5.4)
	gauge             float64    // congestion gauge in [0,1], derived (§5.4)
	lastSampleAt      time.Time
	highSince         time.Time // zero while gauge < watermark
	clearSince        time.Time // zero while gauge >= watermark
	lastAddAt         time.Time
	lastRemoveAt      time.Time
	lastDiagAt        time.Time
	events            []string // ring buffer of add/remove reasons (task 2.5)

	ctrlCh    chan legRecvResult // reuses udp_leg_transport's result type
	dataCh    chan legRecvResult
	closed    chan struct{}
	closeOnce sync.Once

	// LaneAck metering + write gate (§3 B1/B2)
	primaryFlow laneFlow
	// legFlow meters the UDP leg directly: its data writes bypass the stripe
	// lane queues, so only an explicit hook upstream can measure delivery.
	legFlow        laneFlow
	ackRequested   atomic.Bool // peer declared wantTx (gossip): report our rx
	peerWantsTx    atomic.Bool // we include rx in gossip only when asked
	peerWantsGauge atomic.Bool
	peerGauge      atomic.Int32 // peer's congestion gauge 0-255 (-1 = none yet)
	diagPrimaryTx  int64

	// Directional capacity/forward-loss estimate over all lanes of this link
	// (docs/plans/mesh-link-capacity-routing.md). Fed by observeLink on the
	// lane tick; read by the mesh layer for owner selection.
	capacity capacityState

	// Kernel backlog tuning (direct TCP/WS stream carriers): lowat is sized
	// from 2×BDP(baseRTT), clamped [64KB, 512KB]. Grow immediately, shrink
	// slowly after sustained under-use, never below the platform floor.
	// Controller-goroutine-only state; no per-flow maps.
	lowatLastTx   int64
	lowatLastAt   time.Time
	lastLowat     int
	lowatLowSince time.Time // first tick the target stayed below half the current cap
	// dataStartNano is the first time this session carried a mesh data frame.
	// The first stripeLowatWarmup seconds after it keep the conservative
	// creation window: the initial burst's acked rate overstates link capacity
	// (the receiver acks what it got before the bottleneck drops), and growing
	// SNDBUF on it caused a ~40-packet loss event plus seconds of recovery.
	dataStartNano atomic.Int64
	// dataLastAt/burstAt detect the first data after an idle gap. The first
	// few seconds of a cold burst must not grow the window: the acked rate of
	// the initial burst overstates link capacity (the receiver acks what it
	// got before the queue drops), and growing SNDBUF on it caused a ~34-packet
	// loss event that took ~5s to recover.
	dataLastAt time.Time
	burstAt    time.Time

	// gaugeSent tracks the last gauge announced via FrameLaneGauge so the
	// urgent frame fires on watermark crossings (ctrlMu-guarded). gaugeSentAt
	// rate-limits re-announcements while the gauge stays high: a cold start can
	// cross the watermark before the peer's gossip handshake is armed, and
	// without a retry the add-lane signal waits for the next low→high crossing
	// (observed ~11s).
	gaugeSent   float64
	gaugeSentAt time.Time

	// laneQueueDrops counts batches dropped because a lane queue was full and
	// the flow must stay pinned to preserve ordering.
	laneQueueDrops atomic.Uint64
	// pinEscapes counts pin-health escapes: flows re-resolved because their
	// pinned lane stayed below stripePinEscapeFloor weight for
	// stripePinEscapeAfter (§3.6 guard, see pickLanePinned).
	pinEscapes atomic.Uint64
	// readQueueDrops counts inbound data frames tail-dropped because the
	// session dispatch queue was full (the carrier socket keeps draining).
	readQueueDrops atomic.Uint64

	// Primary carrier writer. The primary's synchronous write used to hold the
	// single write goroutine when its loss recovery stalled, so frames already
	// handed to a healthy lane still waited. The primary now has its own writer
	// and bounded queues; control frames keep priority over data.
	primaryDataQ      chan primaryWrite
	primaryCtrlQ      chan primaryWrite
	primaryQueueDrops atomic.Uint64
}

// primaryWrite is one queued write for the primary carrier writer.
type primaryWrite struct {
	frames     []frame.Frame
	isControl  bool
	enqueuedAt time.Time
}

// ReadQueueDrops reports inbound data frames dropped at the dispatch queue.
func (t *stripeTransport) ReadQueueDrops() uint64 { return t.readQueueDrops.Load() }

// observeLink folds the aggregate flow counters into the capacity/forward-loss
// windows. Called on the lane tick (50ms) while the session is alive.
func (t *stripeTransport) observeLink(now time.Time) {
	lanes := t.snapshotLanes()
	tx, acked, frames := t.totalLinkCounters(lanes)
	t.capacity.observe(now, tx, acked, frames, t.linkBacklogged(lanes, tx, acked))
}

// linkBacklogged reports whether the direction had data waiting on the path at
// this instant: locally queued on the primary/lane carrier, blocked by the
// peer's credit gate, or written but not yet reported delivered (in flight).
//
// In-flight matters because a bulk sender outrunning a slow carrier does not
// keep our queues non-empty: the kernel send buffer absorbs the writes, the
// writer returns, and the local queues drain while the pipe stays full for a
// full bandwidth-delay product. Without it, every interval of a genuine bulk
// transfer looks application-limited and no capacity sample is ever taken
// (BBR is_app_limited is about an empty pipe, not empty local queues).
func (t *stripeTransport) linkBacklogged(lanes []*stripeLane, tx, acked uint64) bool {
	return linkBacklog(len(t.primaryDataQ), laneQueueLen(lanes), t.writeCreditFor(lanes), tx, acked)
}

// linkBacklog is linkBacklogged's pure decision, kept separate so the busy
// rule can be tested without a live carrier.
func linkBacklog(primaryQ, laneQ int, credit int64, tx, acked uint64) bool {
	return primaryQ > 0 || laneQ > 0 || credit <= 0 || tx > acked
}

func laneQueueLen(lanes []*stripeLane) int {
	n := 0
	for _, l := range lanes {
		n += len(l.queue)
	}
	return n
}

// totalLinkCounters sums payload bytes, peer-confirmed delivered bytes and
// frames written over the primary carrier, every stripe lane, and the UDP leg.
func (t *stripeTransport) totalLinkCounters(lanes []*stripeLane) (tx, acked, frames uint64) {
	tx = t.primaryFlow.tx.Load() + t.legFlow.tx.Load()
	acked = t.primaryFlow.ackedCount() + t.legFlow.ackedCount()
	frames = t.primaryFlow.txFrames.Load() + t.legFlow.txFrames.Load()
	for _, l := range lanes {
		tx += l.flow.tx.Load()
		acked += l.flow.ackedCount()
		frames += l.flow.txFrames.Load()
	}
	return tx, acked, frames
}

// CapacityBps is the directional delivered-rate estimate (0 = not measured).
func (t *stripeTransport) CapacityBps() uint64 {
	return t.capacity.capacity(time.Now())
}

// ForwardLossRate is the forward delivery loss over the last 60s. ok=false
// when too little traffic crossed the link to judge.
func (t *stripeTransport) ForwardLossRate() (float64, bool) {
	return t.capacity.forwardLoss(time.Now())
}

func newStripeTransport(base frame.FrameTransport, cfg stripeConfig) *stripeTransport {
	t := &stripeTransport{
		base:         base,
		salt:         rand.Uint32(),
		cfg:          cfg,
		affinity:     make(map[uint32]affinityPin),
		ctrlCh:       make(chan legRecvResult, 16),
		dataCh:       make(chan legRecvResult, stripeDataDispatchDepth),
		closed:       make(chan struct{}),
		peerGauge:    atomic.Int32{},
		primaryDataQ: make(chan primaryWrite, primaryDataDepth),
		primaryCtrlQ: make(chan primaryWrite, primaryCtrlDepth),
	}
	t.peerGauge.Store(-1)
	go t.baseReadLoop()
	go t.flowLoop()
	go t.affinityJanitorLoop()
	go t.primaryWriter()
	// Kernel-backlog tuning applies to both roles: passive sessions have no
	// lane dialer, but they still send data and otherwise keep the creation
	// default forever (bulk uploads then build a second-scale HOL queue in
	// front of interactive frames).
	go t.lowatLoop()
	if cfg.dialLane != nil {
		go t.controllerLoop()
	}
	return t
}

func (t *stripeTransport) String() string { return "stripe" }

// attachLane registers an established extra data lane and starts its writer
// and reader goroutines. Called by the active side after its StripeAttach
// dial and by the passive side on attaching an inbound leg (design §5.2).
// attachLane returns false when the per-session lane cap is reached; the
// caller must close the transport in that case (D11).
func (t *stripeTransport) attachLane(id uint32, tr frame.FrameTransport) bool {
	return t.attachLaneKind(id, tr, false)
}

// attachLaneKind registers an extra data lane. warm marks a pre-created
// carrier that must survive the idle age-out (see controllerTick).
func (t *stripeTransport) attachLaneKind(id uint32, tr frame.FrameTransport, warm bool) bool {
	t.mu.Lock()
	if len(t.lanes) >= stripeMaxLanes {
		t.mu.Unlock()
		util.LogModuleWarn("stripe", "[STRIPE] lane cap reached (%d), rejecting lane %d", stripeMaxLanes, id)
		return false
	}
	l := &stripeLane{
		id:        id,
		transport: tr,
		queue:     make(chan []frame.Frame, stripeLaneQueueDepth),
		done:      make(chan struct{}),
		warm:      warm,
	}
	l.probe.outstanding = make(map[uint32]time.Time)
	t.lanes = append(t.lanes, l)
	t.mu.Unlock()
	// A lane-set change restarts idle aging. clearSince may have been armed
	// while the session had no extra lanes; without this reset the very next
	// controller tick sees "lane exists + idle ≥ stripeClearSustain" and
	// removes the lane it just gained (1 Hz warm-lane churn with WS carriers).
	t.ctrlMu.Lock()
	t.clearSince = time.Time{}
	t.ctrlMu.Unlock()
	// Lane set changed: every flow re-resolves on its next send (§3.6).
	t.dropAffinity()
	go t.laneWriter(l)
	go t.laneReadLoop(l)
	return true
}

// laneCount returns the number of dynamic lanes currently attached
// (primary lane excluded).
func (t *stripeTransport) laneCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.lanes)
}

func (t *stripeTransport) snapshotLanes() []*stripeLane {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]*stripeLane(nil), t.lanes...)
}

// nonWarmLaneCount returns the dynamic lanes eligible for idle age-out.
// Warm lanes are deliberately pre-created and never age out (see stripeLane.warm).
func (t *stripeTransport) nonWarmLaneCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, l := range t.lanes {
		if !l.warm {
			n++
		}
	}
	return n
}

// removeLane detaches a dead lane; its affinity flows rehash across the
// remaining lanes on the next SendBatch (§5.6). Idempotent: the controller
// and the lane's own writer/reader goroutines can race the same lane, and a
// second call must not log, rehash or close again.
func (t *stripeTransport) removeLane(l *stripeLane) {
	t.mu.Lock()
	found := false
	for i, x := range t.lanes {
		if x == l {
			t.lanes = append(t.lanes[:i], t.lanes[i+1:]...)
			found = true
			break
		}
	}
	remain := len(t.lanes)
	t.mu.Unlock()
	if !found {
		return
	}
	util.LogModuleInfo("p2p", "[STRIPE] remove lane stripeID=%d (lanes=%d)", l.id, remain)
	// Lane set changed: affinity flows rehash across the survivors on the
	// next SendBatch (§3.6 accepted transient).
	t.dropAffinity()
	l.close()
	l.transport.Close()
}

// --- send path ---

// splittable reports whether a frame may ride a dynamic lane: only non-DNS
// mesh packets participate in flow splitting (§5.3); control/DNS frames
// always take the primary lane.
func splittable(frameType byte, payload []byte) bool {
	return frameType == frame.FrameMeshPacket && !isDNSPacket(payload)
}

// currentWeight folds the lane's probe quality into a linkCost-like weight,
// relative to the lane's own sliding-min srtt baseline (§5.4/§六 self-normalized):
// 1/(1 + (srtt−base)/max(base,floor) + lossPenalty·loss). No probe sample or
// no baseline yet → neutral 1.0 so a fresh lane immediately attracts traffic
// (and probe evidence). Lifetime loss counters are used; phase 4.6 re-tunes
// the shape.
func (l *stripeLane) currentWeight() float64 {
	l.probe.mu.Lock()
	defer l.probe.mu.Unlock()
	if l.probe.srtt <= 0 || l.probe.srttBase <= 0 {
		return 1.0
	}
	base := l.probe.srttBase
	if base < stripeBaselineFloor {
		base = stripeBaselineFloor
	}
	rel := float64(l.probe.srtt-base) / float64(base)
	if rel < 0 {
		rel = 0 // a lane faster than its own baseline pays no srtt penalty
	}
	loss := 0.0
	if l.probe.sent > 0 {
		loss = float64(l.probe.lost) / float64(l.probe.sent)
	}
	return 1.0 / (1.0 + rel + stripeWeightLossPenalty*loss)
}

// probeSRTT returns the lane's current srtt EMA (0 = no sample yet).
func (l *stripeLane) probeSRTT() time.Duration {
	l.probe.mu.Lock()
	defer l.probe.mu.Unlock()
	return l.probe.srtt
}

// probeLossRate returns lost/sent over the lane's lifetime (0 when idle).
func (l *stripeLane) probeLossRate() float64 {
	l.probe.mu.Lock()
	defer l.probe.mu.Unlock()
	if l.probe.sent == 0 {
		return 0
	}
	return float64(l.probe.lost) / float64(l.probe.sent)
}

// scoreMix is a splitmix64 finalizer over (flow key, lane identity),
// normalized to (0,1) — deterministic per (flow, lane) pair, uniformly
// distributed, so argmax across lanes is rendezvous (highest random weight).
func scoreMix(flowKey uint32, laneID uint32) float64 {
	x := uint64(flowKey)<<32 | uint64(laneID)
	x += 0x9E3779B97F4A7C15
	x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9
	x = (x ^ (x >> 27)) * 0x94D049BB133111EB
	x ^= x >> 31
	return (float64(x>>11) + 0.5) / float64(uint64(1)<<53)
}

// pickLane chooses the outbound lane for one splittable frame by weighted
// rendezvous (design §六): every candidate — primary (laneID 0, weight 1)
// and each dynamic lane — scores hash(flow, candidate)·weight, the argmax
// wins. Lane set changes therefore remap only the flows the changed
// candidate steals (minimal remapping, §5.6/3.4). Returns nil = primary.
//
// Only used for first-contact resolution; live flows ride the sticky
// affinity table (pickLanePinned, §3.6).
func (t *stripeTransport) pickLane(key uint32, lanes []*stripeLane) *stripeLane {
	bestScore := scoreMix(key, 0) // primary lane, weight 1.0
	var best *stripeLane
	for _, l := range lanes {
		s := scoreMix(key, l.id) * l.currentWeight()
		if s > bestScore {
			bestScore = s
			best = l
		}
	}
	return best
}

// pickLaneAvoiding re-resolves a flow excluding one lane (pin escape).
// Rendezvous already down-weights degraded candidates, but the just-escaped
// lane is excluded outright so a healthier sibling wins. Falls back to the
// full pick when exclusion empties the set: re-pinning the degraded lane is
// ordering-neutral (same destination) and merely restarts the escape timer.
func (t *stripeTransport) pickLaneAvoiding(key uint32, lanes []*stripeLane, avoid *stripeLane) *stripeLane {
	var filtered []*stripeLane
	for _, l := range lanes {
		if l != avoid {
			filtered = append(filtered, l)
		}
	}
	if len(filtered) == 0 {
		return t.pickLane(key, lanes)
	}
	return t.pickLane(key, filtered)
}

// pickLanePinned resolves the outbound lane for one splittable frame using
// the sticky affinity table (§3.6): a flow's binding survives probe-weight
// drift; only lane set changes (attach/remove → table dropped) re-map flows.
// Misses resolve via weighted rendezvous and are cached.
func (t *stripeTransport) pickLanePinned(payload []byte, lanes []*stripeLane) *stripeLane {
	key := flowHash32(t.salt, payload)
	now := time.Now().UnixNano()
	t.mu.Lock()
	if e, ok := t.affinity[key]; ok {
		if e.lane == nil {
			// Pinned to the primary lane — always alive.
			e.seen = now
			t.affinity[key] = e
			t.mu.Unlock()
			return nil
		}
		// Confirm the pinned lane is still attached; the table is dropped on
		// lane set changes, so a hit implies membership — but a lane removed
		// without invalidation (defensive) must fall through to re-resolve.
		stillThere := false
		for _, x := range lanes {
			if x == e.lane {
				stillThere = true
				break
			}
		}
		if stillThere {
			// Pin health escape (§3.6 guard): weight drift alone never remaps
			// a live flow, but a lane that stays degraded (currentWeight
			// < stripePinEscapeFloor, i.e. srtt ≳3× its own baseline or heavy
			// probe loss) for stripePinEscapeAfter lets the flow re-resolve
			// once — the same accepted transient as a lane-set rehash, but
			// per-flow and gated on sustained degradation, so ordering is the
			// default and escape the exception. Without this, a flow pinned
			// during a lane's bad period stays slow for its whole lifetime
			// (console 2026-11-23, candidate 2).
			w := e.lane.currentWeight()
			if w < stripePinEscapeFloor {
				if e.degradedSince == 0 {
					e.degradedSince = now
				} else if now-e.degradedSince >= stripePinEscapeAfter.Nanoseconds() {
					delete(t.affinity, key)
					t.bumpPinLocked(e.lane, -1)
					t.pinEscapes.Add(1)
					util.LogModuleInfo("p2p", "[STRIPE] pin escape: lane %d weight %.2f degraded ≥%v, flow re-resolves (escapes=%d)",
						e.lane.id, w, stripePinEscapeAfter, t.pinEscapes.Load())
					t.mu.Unlock()
					l := t.pickLaneAvoiding(key, lanes, e.lane)
					t.mu.Lock()
					if existing, ok := t.affinity[key]; ok {
						existing.seen = now
						t.affinity[key] = existing
						t.mu.Unlock()
						return existing.lane
					}
					if len(t.affinity) >= stripeAffinityCap {
						t.resetPinsLocked()
					}
					t.affinity[key] = affinityPin{lane: l, seen: now}
					t.bumpPinLocked(l, 1)
					t.mu.Unlock()
					return l
				}
			} else if e.degradedSince != 0 {
				// Weight recovered before the window elapsed: clear the stamp
				// so a transient spike never escapes a pinned flow.
				e.degradedSince = 0
			}
			e.seen = now
			t.affinity[key] = e
			t.mu.Unlock()
			return e.lane
		}
		delete(t.affinity, key)
		t.bumpPinLocked(e.lane, -1)
	}
	t.mu.Unlock()

	// Miss: weighted rendezvous (quality-aware placement for new flows).
	l := t.pickLane(key, lanes)
	if key == 0 {
		// flowHash32 returns 0 for non-IPv4/truncated payloads; those all
		// share a key, and pinning them to one lane would serialize unrelated
		// traffic — leave them unpinned (resolved per send).
		return l
	}
	t.mu.Lock()
	if existing, ok := t.affinity[key]; ok {
		// Another frame resolved this flow between the unlock above and now.
		existing.seen = now
		t.affinity[key] = existing
		t.mu.Unlock()
		return existing.lane
	}
	if len(t.affinity) >= stripeAffinityCap {
		t.resetPinsLocked()
	}
	// Idle-carrier spread, decided under t.mu so two concurrent first-frames
	// (bulk and interactive) cannot both observe the same carrier as idle and
	// collide. Dynamic lanes are preferred over the primary: the primary now
	// has its own writer + data queue, and putting the first two long flows on
	// lanes keeps the primary for control and overflow. Only when every lane
	// already owns a flow does rendezvous quality decide (the primary included).
	if t.pinCount(l) > 0 || l == nil {
		var bestIdle *stripeLane
		idleFound := false
		bestScore := 0.0
		for _, cand := range lanes {
			if cand.pinned.Load() != 0 {
				continue
			}
			s := scoreMix(key, cand.id) * cand.currentWeight()
			if !idleFound || s > bestScore {
				bestIdle, idleFound, bestScore = cand, true, s
			}
		}
		switch {
		case idleFound:
			l = bestIdle
		case t.primaryPinned.Load() == 0 && t.pinCount(l) > 0:
			// Every lane is taken but the primary is free: use it rather than
			// colliding with a busy lane.
			l = nil
		}
	}
	// Explicitly cache "primary" (lane nil) so a later weight flip cannot
	// promote a lane above the primary for this flow.
	t.affinity[key] = affinityPin{lane: l, seen: now}
	t.bumpPinLocked(l, 1)
	t.mu.Unlock()
	return l
}

// pinCount / bumpPinLocked / resetPinsLocked maintain the per-carrier pinned
// flow counts used by the idle-carrier spread. nil means the primary carrier.
func (t *stripeTransport) pinCount(l *stripeLane) int32 {
	if l == nil {
		return t.primaryPinned.Load()
	}
	return l.pinned.Load()
}

// inColdStartWindow reports whether the session is within
// stripeColdDataWindow of its first data frame.
func (t *stripeTransport) inColdStartWindow() bool {
	n := t.dataStartNano.Load()
	return n != 0 && time.Since(time.Unix(0, n)) < stripeColdDataWindow
}

func (t *stripeTransport) bumpPinLocked(l *stripeLane, delta int32) {
	if l == nil {
		t.primaryPinned.Add(delta)
		return
	}
	l.pinned.Add(delta)
}

// resetPinsLocked drops all affinities and zeroes the counters. Caller holds
// t.mu. The affinity table is dropped wholesale on lane set changes, so the
// counts are rebuilt by the next flow resolutions.
func (t *stripeTransport) resetPinsLocked() {
	t.affinity = make(map[uint32]affinityPin)
	t.primaryPinned.Store(0)
	for _, l := range t.lanes {
		l.pinned.Store(0)
	}
}

// affinityJanitorLoop expires pins of flows that have been idle for
// stripeAffinityIdleTTL. Without it, pinned counts only grow and a later bulk
// transfer finds every carrier "occupied", disabling the idle-carrier spread.
func (t *stripeTransport) affinityJanitorLoop() {
	tick := time.NewTicker(stripeAffinitySweep)
	defer tick.Stop()
	for {
		select {
		case <-t.closed:
			return
		case now := <-tick.C:
			t.expireAffinity(now)
		}
	}
}

func (t *stripeTransport) expireAffinity(now time.Time) {
	cutoff := now.Add(-stripeAffinityIdleTTL).UnixNano()
	t.mu.Lock()
	for k, e := range t.affinity {
		if e.seen < cutoff {
			delete(t.affinity, k)
			t.bumpPinLocked(e.lane, -1)
		}
	}
	t.mu.Unlock()
}

// dropAffinity invalidates the per-flow lane pin. Called on lane set changes.
func (t *stripeTransport) dropAffinity() {
	t.mu.Lock()
	t.resetPinsLocked()
	t.mu.Unlock()
}

// primaryWriter owns every write to the primary carrier. Control frames are
// drained first; data follows. A stalled primary write blocks only this
// goroutine, never frames already queued on a healthy lane.
func (t *stripeTransport) primaryWriter() {
	for {
		select {
		case <-t.closed:
			return
		case w := <-t.primaryCtrlQ:
			t.writePrimary(w)
			continue
		default:
		}
		select {
		case <-t.closed:
			return
		case w := <-t.primaryCtrlQ:
			t.writePrimary(w)
		case w := <-t.primaryDataQ:
			t.writePrimary(w)
		}
	}
}

func (t *stripeTransport) writePrimary(w primaryWrite) {
	var err error
	if w.isControl {
		f := w.frames[0]
		err = t.base.Send(f.Type, f.Payload, true)
	} else {
		var n int
		for _, f := range w.frames {
			n += len(f.Payload)
		}
		err = t.base.SendBatch(w.frames)
		t.primaryFlow.onSent(n, len(w.frames), w.enqueuedAt)
		t.sampleSojourn(w.enqueuedAt)
	}
	if err != nil {
		util.LogModuleWarn("p2p", "[STRIPE] primary write error: %v", err)
		t.Close()
	}
}

// enqueuePrimaryControl blocks only when the control queue is full (control is
// never dropped). Volume is low (gossip/ping/lane acks), so this does not
// reintroduce the data-path HOL.
func (t *stripeTransport) enqueuePrimaryControl(ft byte, payload []byte) error {
	w := primaryWrite{
		frames:     []frame.Frame{{Type: ft, Payload: payload, Control: true}},
		isControl:  true,
		enqueuedAt: time.Now(),
	}
	select {
	case t.primaryCtrlQ <- w:
		return nil
	case <-t.closed:
		return io.ErrClosedPipe
	}
}

// enqueuePrimaryData applies backpressure when the primary carrier is the only
// path, and tail-drops only when dynamic lanes can carry the flow instead.
//
// With no lanes, a drop is pure loss for the inner TCP: a bulk run over a
// single carrier measured PrimaryDrops growing by hundreds of frames, and each
// drop forced a retransmission that collapsed that flow's cwnd — the slow flows
// then hit the peer's throughput/idle close. Blocking here stops DRR draining,
// backs up the data queues and reader goroutines, and lets the kernel receive
// window close: the same lossless backpressure drrLoop already relies on.
// With lanes present, a full primary must not stall the shared write loop that
// also feeds healthy lanes, so the old non-blocking drop stays.
func (t *stripeTransport) enqueuePrimaryData(frames []frame.Frame) {
	if len(frames) == 0 {
		return
	}
	w := primaryWrite{frames: frames, enqueuedAt: time.Now()}
	if len(t.snapshotLanes()) == 0 {
		select {
		case t.primaryDataQ <- w:
		case <-t.closed:
		}
		return
	}
	select {
	case t.primaryDataQ <- w:
	case <-t.closed:
	default:
		t.primaryQueueDrops.Add(1)
		if util.GetModuleLogLevel("p2p") <= util.LogLevelDebug {
			util.LogModuleDebug("p2p", "[STRIPE] primary queue full, dropped %d frames", len(frames))
		}
	}
}

func (t *stripeTransport) Send(frameType byte, payload []byte, isControl bool) error {
	if frameType == frame.FrameMeshPacket && !isControl && t.dataStartNano.Load() == 0 {
		t.dataStartNano.CompareAndSwap(0, time.Now().UnixNano())
	}
	if isControl {
		return t.enqueuePrimaryControl(frameType, payload)
	}
	lanes := t.snapshotLanes()
	if len(lanes) == 0 || !splittable(frameType, payload) {
		t.enqueuePrimaryData([]frame.Frame{{Type: frameType, Payload: payload}})
		return nil
	}
	l := t.pickLanePinned(payload, lanes)
	if l == nil {
		t.enqueuePrimaryData([]frame.Frame{{Type: frameType, Payload: payload}})
		return nil
	}
	batch := []frame.Frame{{Type: frameType, Payload: payload}}
	st, err := t.laneEnqueue(l, batch)
	if err != nil || st == laneEnqueued || st == laneDropped {
		// Enqueued, or dropped on a full lane while keeping the flow pinned.
		return err
	}
	// laneFallback: the lane is dead, safe to repin and use the primary.
	t.enqueuePrimaryData(batch)
	return nil
}

// laneEnqueue never waits (D10): a full lane sends the whole batch — one
// flow group — to the primary lane and pins those flows there. Waiting on a
// full lane would stall the session write loop and still allow cross-batch
// reordering; a per-flow path change happens at most once.
// laneEnqueue outcomes.
const (
	laneEnqueued = iota // batch queued on the lane
	laneFallback        // lane is dead: caller may repin and use the primary lane
	laneDropped         // lane queue full: drop batch, keep the flow's affinity
)

// laneEnqueue queues a batch on l, optionally fair-queueing it by inner flow
// when the lab switch is on. The per-flow chunks preserve order within each
// flow; a dead lane falls the remaining chunks back to the primary.
func (t *stripeTransport) laneEnqueue(l *stripeLane, batch []frame.Frame) (int, error) {
	if !LaneFairQEnabled() || len(batch) <= 1 {
		return t.laneEnqueueOne(l, batch)
	}
	chunks := fairLaneBatches(t.salt, batch, laneFairQFrames, laneFairQBytes)
	result := laneEnqueued
	for i, chunk := range chunks {
		st, err := t.laneEnqueueOne(l, chunk)
		if err != nil {
			return st, err
		}
		if st != laneEnqueued {
			result = st
		}
		if st == laneFallback {
			for _, rest := range chunks[i+1:] {
				t.enqueuePrimaryData(rest)
			}
			return st, nil
		}
	}
	return result, nil
}

// laneEnqueueOne tries to queue a batch on l without blocking.
//
// Ordering rule (v5 "per-flow lane affinity"): a flow pinned to a lane must not
// be moved to another path while frames of that flow may still be in flight on
// the lane — doing so makes the same inner TCP flow arrive over two paths and
// reorders it, which collapses the sender's cwnd. So a full queue drops the
// batch (mesh data is an overlay; inner TCP retransmits) and KEEPS the
// affinity. Only a dead lane (writer exited, queue drained) may be repinned.
func (t *stripeTransport) laneEnqueueOne(l *stripeLane, batch []frame.Frame) (int, error) {
	select {
	case l.queue <- batch:
		return laneEnqueued, nil
	case <-l.done:
		t.repinPrimary(batch)
		return laneFallback, nil
	case <-t.closed:
		return laneFallback, io.ErrClosedPipe
	default:
		n := t.laneQueueDrops.Add(1)
		// Silent lane drops are hidden loss from the inner TCP's point of view:
		// it only sees retransmission timeouts and backs off. Surface the first
		// drop and then every 100 so a full lane during carrier backpressure is
		// visible without flooding the log.
		if n == 1 || n%100 == 0 {
			util.LogModuleWarn("p2p", "[STRIPE] lane %d queue full, dropped batch (total=%d)", l.id, n)
		}
		return laneDropped, nil
	}
}

// LaneQueueDrops reports batches dropped because a lane queue was full.
func (t *stripeTransport) LaneQueueDrops() uint64 { return t.laneQueueDrops.Load() }

// PrimaryQueueDrops reports batches dropped because the primary data queue was full.
func (t *stripeTransport) PrimaryQueueDrops() uint64 { return t.primaryQueueDrops.Load() }

func (t *stripeTransport) repinPrimary(batch []frame.Frame) {
	now := time.Now().UnixNano()
	t.mu.Lock()
	for _, f := range batch {
		if key := flowHash32(t.salt, f.Payload); key != 0 {
			if e, ok := t.affinity[key]; ok {
				t.bumpPinLocked(e.lane, -1)
			}
			t.affinity[key] = affinityPin{seen: now}
			t.primaryPinned.Add(1)
		}
	}
	t.mu.Unlock()
}

func (t *stripeTransport) SendBatch(frames []frame.Frame) error {
	if t.dataStartNano.Load() == 0 {
		for _, f := range frames {
			if f.Type == frame.FrameMeshPacket && !f.Control {
				t.dataStartNano.CompareAndSwap(0, time.Now().UnixNano())
				break
			}
		}
	}
	lanes := t.snapshotLanes()
	if len(lanes) == 0 {
		var primaryData, primaryCtrl []frame.Frame
		for _, f := range frames {
			if f.Control {
				primaryCtrl = append(primaryCtrl, f)
			} else {
				primaryData = append(primaryData, f)
			}
		}
		for _, f := range primaryCtrl {
			if err := t.enqueuePrimaryControl(f.Type, f.Payload); err != nil {
				return err
			}
		}
		t.enqueuePrimaryData(primaryData)
		return nil
	}
	var primaryData, primaryCtrl []frame.Frame
	perLane := make(map[*stripeLane][]frame.Frame)
	for _, f := range frames {
		if !splittable(f.Type, f.Payload) {
			if f.Control {
				primaryCtrl = append(primaryCtrl, f)
			} else {
				primaryData = append(primaryData, f)
			}
			continue
		}
		l := t.pickLanePinned(f.Payload, lanes)
		if l == nil {
			primaryData = append(primaryData, f)
			continue
		}
		perLane[l] = append(perLane[l], f)
	}
	// Control first so the primary writer sees priority order; the writer also
	// drains its control queue ahead of data.
	for _, f := range primaryCtrl {
		if err := t.enqueuePrimaryControl(f.Type, f.Payload); err != nil {
			return err
		}
	}
	t.enqueuePrimaryData(primaryData)
	for l, batch := range perLane {
		st, err := t.laneEnqueue(l, batch)
		if err != nil {
			return err
		}
		switch st {
		case laneDropped:
			// Full lane: drop and keep the flow pinned (see laneEnqueue).
			// The inner TCP retransmits; moving to the primary lane here would
			// reorder this flow against frames still queued on the lane.
			if util.GetModuleLogLevel("p2p") <= util.LogLevelDebug {
				var dropped int
				for _, f := range batch {
					dropped += len(f.Payload)
				}
				util.LogModuleDebug("p2p", "[STRIPE] lane %d queue full, dropped %d frames/%dB (flow stays pinned)",
					l.id, len(batch), dropped)
			}
		case laneFallback:
			t.enqueuePrimaryData(batch)
		}
	}
	return nil
}

func (t *stripeTransport) firstErr(cur, next error) error {
	if cur != nil {
		return cur
	}
	return next
}

// laneWriter drains one lane's outbound queue. A write failure kills the
// lane (the session and remaining lanes keep going).
func (t *stripeTransport) laneWriter(l *stripeLane) {
	for {
		select {
		case <-l.done:
			return
		case <-t.closed:
			return
		case batch := <-l.queue:
			var totalBytes int
			for _, f := range batch {
				totalBytes += len(f.Payload)
			}
			if err := l.transport.SendBatch(batch); err != nil {
				util.LogModuleWarn("p2p", "[STRIPE] lane %d write failed, removing lane: %v", l.id, err)
				t.removeLane(l)
				return
			}
			l.framesSent.Add(uint64(len(batch)))
			l.bytesSent.Add(uint64(totalBytes))
			l.flow.onSent(totalBytes, len(batch), time.Now())
		}
	}
}

// --- recv path ---

// baseReadLoop pumps the primary lane into the shared channels, preserving
// control priority (udp_leg_transport.baseReadLoop pattern).
func (t *stripeTransport) baseReadLoop() {
	for {
		ft, payload, err := t.base.Recv()
		if err != nil {
			select {
			case t.ctrlCh <- legRecvResult{err: err}:
			case <-t.closed:
			}
			return
		}
		if ft == frame.FrameLaneAck {
			t.handleLaneAck(payload)
			frame.ReturnBuffer(payload)
			continue
		}
		if ft == frame.FrameLaneGauge {
			t.handleLaneGauge(payload)
			frame.ReturnBuffer(payload)
			continue
		}
		if ft != frame.FrameMeshPacket {
			select {
			case t.ctrlCh <- legRecvResult{frameType: ft, payload: payload}:
			case <-t.closed:
				frame.ReturnBuffer(payload)
				return
			}
			continue
		}
		// Data frames must never block the carrier read loop. A stalled
		// consumer previously filled dataCh, which stopped reading the socket:
		// the advertised receive window collapsed (ss showed rcv_rtt in the
		// seconds-to-minutes range) and the peer's ACK/control stream stalled.
		// Tail-drop on a full dispatch queue instead; the inner TCP retransmits
		// (mesh is an overlay) while pongs/ACKs and the window keep flowing.
		select {
		case t.dataCh <- legRecvResult{frameType: ft, payload: payload, flow: &t.primaryFlow}:
		case <-t.closed:
			frame.ReturnBuffer(payload)
			return
		default:
			n := t.readQueueDrops.Add(1)
			if n == 1 || n%100 == 0 {
				util.LogModuleWarn("p2p", "[STRIPE] dispatch queue full, dropped frame (total=%d)", n)
			}
			frame.ReturnBuffer(payload)
		}
	}
}

// laneReadLoop pumps one lane into the shared channels. Lanes accept only
// mesh data and link probes; a control/gossip frame on a lane is a protocol
// error (warn + drop, §5.5). A read error kills only the lane.
func (t *stripeTransport) laneReadLoop(l *stripeLane) {
	for {
		ft, payload, err := l.transport.Recv()
		if err != nil {
			select {
			case <-t.closed:
			default:
				util.LogModuleDebug("p2p", "[STRIPE] lane %d read ended, removing lane: %v", l.id, err)
				t.removeLane(l)
			}
			return
		}
		switch ft {
		case frame.FrameMeshPacket:
			select {
			case t.dataCh <- legRecvResult{frameType: ft, payload: payload, flow: &l.flow}:
			case <-t.closed:
				frame.ReturnBuffer(payload)
				return
			}
		case frame.FrameLinkPing:
			// Lane-internal probe (task 2.1): answer on the same lane,
			// never surface to the session.
			t.replyLanePing(l, payload)
		case frame.FrameLinkPong:
			t.handleLanePong(l, payload)
		default:
			util.LogModuleWarn("p2p", "[STRIPE] control frame 0x%02x on lane %d, dropping", ft, l.id)
			frame.ReturnBuffer(payload)
		}
	}
}

// replyLanePing answers a lane probe with a pong on the same lane, echoing
// timestamp and seq (PingInfo wire format, same as session-level probes —
// old code paths treat it uniformly).
func (t *stripeTransport) replyLanePing(l *stripeLane, payload []byte) {
	var ping PingInfo
	if err := json.Unmarshal(payload, &ping); err != nil {
		util.LogModuleDebug("p2p", "[STRIPE] lane %d invalid probe ping: %v", l.id, err)
		frame.ReturnBuffer(payload)
		return
	}
	frame.ReturnBuffer(payload)
	data, err := json.Marshal(PingInfo{Timestamp: ping.Timestamp, Seq: ping.Seq})
	if err != nil {
		return
	}
	select {
	case l.queue <- []frame.Frame{{Type: frame.FrameLinkPong, Payload: data}}:
	case <-l.done:
	case <-t.closed:
	default:
		// Probe reply yields to data; the prober counts the lost pong.
	}
}

// handleLanePong matches a pong against this lane's outstanding probes and
// folds the RTT into the lane's srtt EMA. Unmatched pongs are dropped.
func (t *stripeTransport) handleLanePong(l *stripeLane, payload []byte) {
	var pong PingInfo
	if err := json.Unmarshal(payload, &pong); err != nil {
		frame.ReturnBuffer(payload)
		return
	}
	frame.ReturnBuffer(payload)
	l.probe.mu.Lock()
	if at, ok := l.probe.outstanding[pong.Seq]; ok {
		rtt := time.Since(at)
		if rtt <= 0 {
			// Windows clock granularity can round a same-tick round trip to
			// zero; keep the sample so srtt stays meaningful.
			rtt = time.Nanosecond
		}
		if l.probe.srtt == 0 {
			l.probe.srtt = rtt
		} else {
			l.probe.srtt += (rtt - l.probe.srtt) / 8
		}
		// Sliding-min baseline of the lane's own srtt (BBR RTprop shape,
		// §5.4): a lane is only "slow" relative to how fast it used to be.
		now := time.Now()
		if l.probe.srttBase == 0 || rtt < l.probe.srttBase || now.Sub(l.probe.srttBaseAt) >= stripeBaselineWindow {
			l.probe.srttBase = rtt
			l.probe.srttBaseAt = now
		}
		l.probe.lastPongAt = now
		delete(l.probe.outstanding, pong.Seq)
	}
	l.probe.mu.Unlock()
}

func (t *stripeTransport) Recv() (byte, []byte, error) {
	// Priority: non-blocking check for control frames
	select {
	case r := <-t.ctrlCh:
		return r.frameType, r.payload, r.err
	default:
	}
	select {
	case r := <-t.ctrlCh:
		return r.frameType, r.payload, r.err
	case r := <-t.dataCh:
		// Lane rx advances when the frame is handed to the session consumer,
		// not when the carrier read loop dequeued it. Counting at read time
		// acknowledged bytes still sitting in dataCh, so the peer's in-flight
		// gate never saw a backed-up receiver and kept pumping frames into the
		// dispatch queue (measured inner RTT 300-1100ms on a 13ms link).
		if r.flow != nil {
			r.flow.onRecv(len(r.payload))
		}
		return r.frameType, r.payload, r.err
	case <-t.closed:
		return 0, nil, io.ErrClosedPipe
	}
}

// --- dynamic controller (tasks 2.x) ---

// sampleSojourn folds one primary-lane send duration into the sojourn EMA
// and refreshes the sliding-min baseline, then derives the congestion gauge
// (§5.4 self-normalized, BBR RTprop shape):
//
//	baseline = sliding min of sojourn over stripeBaselineWindow
//	gauge    = clamp((sojournEMA − baseline) / (max(baseline, floor) × margin), 0, 1)
//
// Congestion only ever pushes sojourn up, so the window's minimum is the
// "uncongested" signature. Absolute ms values never cross environments —
// only the dimensionless margin and watermarks are tuned (phase 4.6).
func (t *stripeTransport) sampleSojourn(start time.Time) {
	if start.IsZero() {
		return
	}
	ms := float64(time.Since(start)) / float64(time.Millisecond)
	now := time.Now()
	t.ctrlMu.Lock()
	if t.sojournSamples == 0 {
		t.sojournEMA = ms
	} else {
		t.sojournEMA += stripeGaugeEMAAlpha * (ms - t.sojournEMA)
	}
	t.sojournSamples++
	if t.baseline == 0 || ms < t.baseline || now.Sub(t.baselineAt) >= stripeBaselineWindow {
		// Window expired: if the gauge has been pinned near max the whole
		// window, congestion is the new normal — escape by re-basing on the
		// current EMA instead of a single (possibly still-congested) sample,
		// and flag the event so the re-baseline is visible in the ring.
		floorMs := float64(stripeBaselineFloor) / float64(time.Millisecond)
		if t.baseline > 0 && now.Sub(t.baselineAt) >= stripeBaselineWindow && t.gauge >= 0.95 {
			t.baseline = t.sojournEMA / (1 + stripeCongestMargin*0.95)
			if t.baseline < floorMs {
				t.baseline = floorMs
			}
			t.rebaselinePending = true
		} else {
			// Clamp to the noise floor: a same-tick sample (ms == 0, common
			// on Windows' coarse clock) must not leave baseline == 0, or the
			// "baseline == 0 means unbootstrapped" sentinel breaks and the
			// next congested sample re-bases the line at congestion level.
			t.baseline = ms
			if t.baseline < floorMs {
				t.baseline = floorMs
			}
		}
		t.baselineAt = now
	}
	t.gauge = t.computeGaugeLocked()
	t.announceGaugeLocked()
	t.lastSampleAt = now
	t.ctrlMu.Unlock()
}

// computeGaugeLocked derives gauge from sojournEMA and baseline (§5.4).
func (t *stripeTransport) computeGaugeLocked() float64 {
	if t.baseline <= 0 || t.sojournSamples == 0 {
		return 0
	}
	base := t.baseline
	if base < float64(stripeBaselineFloor)/float64(time.Millisecond) {
		base = float64(stripeBaselineFloor) / float64(time.Millisecond)
	}
	g := (t.sojournEMA - t.baseline) / (base * stripeCongestMargin)
	if g < 0 {
		g = 0
	}
	if g > 1 {
		g = 1
	}
	return g
}

// controllerLoop drives the add/remove decisions and the per-lane probes.
func (t *stripeTransport) controllerLoop() {
	tick := time.NewTicker(stripeCtrlTick)
	probe := time.NewTicker(stripeProbeInterval)
	defer tick.Stop()
	defer probe.Stop()
	warm := t.warmLanes()
	for {
		select {
		case <-t.closed:
			return
		case <-tick.C:
			t.controllerTick()
			// Warm lanes: pre-create data carriers so the first long flows
			// (bulk vs interactive) can be placed on separate TCP/WS streams.
			// The default comes from the carrier type, not from user config;
			// the congestion controller still adds/removes lanes afterwards.
			// A UDP leg carrying data suppresses warm adds, same as the
			// congestion path.
			udpActive := t.cfg.udpActive != nil && t.cfg.udpActive()
			if warm > 0 && !udpActive && t.laneCount() < warm {
				t.addWarmLane(time.Now())
			}
		case <-probe.C:
			t.probeTick()
		}
	}
}

// warmLanes chooses the automatic warm-lane count for this session. Stream
// carriers (TCP/WS) get two extra lanes by default so the first concurrent
// flows do not share one FIFO; the congestion controller still adds/removes
// lanes afterwards. PHAETHON_WARM_LANES is a lab override gated by
// PHAETHON_LAB=1 (0 disables, N forces N).
func (t *stripeTransport) warmLanes() int {
	if os.Getenv("PHAETHON_LAB") == "1" {
		if v := os.Getenv("PHAETHON_WARM_LANES"); v != "" {
			n, err := strconv.Atoi(v)
			if err == nil && n > 0 {
				if n > stripeMaxLanes {
					n = stripeMaxLanes
				}
				return n
			}
			return 0
		}
	}
	if t.cfg.dialLane == nil {
		return 0
	}
	if sc, ok := t.base.(frame.StreamCarrier); ok && sc.IsStreamCarrier() {
		return 2
	}
	// Independent HTTP request pools (h_tunnel long-poll) already multiplex
	// over several connections; no extra lanes there.
	return 0
}

// addWarmLane dials and attaches one extra lane outside the congestion
// controller. Rate-limited to one per second; lastAddAt is shared with the
// controller under ctrlMu so a warm add and a gauge add cannot storm.
func (t *stripeTransport) addWarmLane(now time.Time) {
	if t.cfg.dialLane == nil {
		return
	}
	t.ctrlMu.Lock()
	if now.Sub(t.lastAddAt) < time.Second {
		t.ctrlMu.Unlock()
		return
	}
	t.lastAddAt = now
	t.ctrlMu.Unlock()
	stripeID, tr, err := t.cfg.dialLane()
	if err != nil || tr == nil {
		if err != nil {
			util.LogModuleWarn("p2p", "[STRIPE] warm lane dial failed: %v", err)
		}
		return
	}
	if !t.attachLaneKind(stripeID, tr, true) {
		tr.Close()
		return
	}
	util.LogModuleInfo("p2p", "[STRIPE] warm lane stripeID=%d lanes=%d/%d", stripeID, t.laneCount(), stripeMaxLanes)
}

// lowatLoop keeps the kernel backlog tuned for every session. It runs
// independently of the lane controller so passive peers (which never add
// dynamic lanes) get the same adaptive cap as active ones. Cheap: one snapshot
// and at most one setsockopt per tick.
func (t *stripeTransport) lowatLoop() {
	tick := time.NewTicker(stripeLowatTick)
	defer tick.Stop()
	for {
		select {
		case <-t.closed:
			return
		case now := <-tick.C:
			t.tuneKernelBacklog(now)
			t.updateLanePacers()
		}
	}
}

func (t *stripeTransport) controllerTick() {
	now := time.Now()

	t.ctrlMu.Lock()
	// Idle decay: with no fresh samples for a full idle window the sojourn
	// EMA is pulled back toward the baseline (not multiplied toward zero —
	// the baseline, not 0, is the "uncongested" anchor, §5.4), so a quiet
	// session reads as clear (and idle lanes age out, §2.3). Active senders
	// keep refreshing lastSampleAt and are never decayed mid-send.
	if !t.lastSampleAt.IsZero() && now.Sub(t.lastSampleAt) >= stripeGaugeIdleDecay {
		t.sojournEMA += (t.baseline - t.sojournEMA) * stripeGaugeDecayPerTick
		t.gauge = t.computeGaugeLocked()
		t.announceGaugeLocked()
	}
	// The peer's gauge is the sender-side congestion signal for a passive
	// session: the side that owns the bulk backlog reports it, but it cannot
	// dial lanes itself. Treat peerHigh as a first-class add trigger so the
	// active side can split flows onto a second carrier before the shared
	// ordered TCP's loss recovery HOL-blocks interactive traffic.
	peerHigh := t.peerGauge.Load() >= int32(stripeGaugeHighWatermark*255)
	high := t.gauge >= stripeGaugeHighWatermark || peerHigh
	switch {
	case high:
		if t.highSince.IsZero() {
			t.highSince = now
		}
		t.clearSince = time.Time{}
	default:
		t.highSince = time.Time{}
		// The idle timer only accrues while there is something to age out.
		// Arming it during an empty (or warm-only) lane set made the next
		// add instantly removable, churning warm lanes every controller tick.
		if t.nonWarmLaneCount() == 0 {
			t.clearSince = time.Time{}
		} else if t.clearSince.IsZero() {
			t.clearSince = now
		}
	}
	udpActive := t.cfg.udpActive != nil && t.cfg.udpActive()
	if udpActive {
		// UDP leg carries the data (design §7): no new lanes while Active.
		t.highSince = time.Time{}
	}
	// §2.6 gauge signal switch: when the credit gate is *actually enforced*
	// (async carrier without kernel backlog bound), more lanes cannot drain
	// process-EXTERNAL backlog, so freeze adds. Kernel-backed carriers bypass
	// the gate in peerWriteLoop; freezing on isGated() there permanently
	// disabled lane creation (observed: zero [STRIPE] add lane ever).
	gateEngaged := !t.KernelBacklogLimited() && t.primaryFlow.isGated()
	sustain := stripeAddSustain
	interval := stripeAddInterval
	maxLanes := stripeMaxLanes
	if peerHigh && t.gauge < stripeGaugeHighWatermark {
		// Sender-side signal: react in seconds, not the 30s local-sender
		// window, and cap the fan-out so a lossy WAN does not get flooded
		// with redundant carriers.
		sustain = stripePeerAddSustain
		interval = stripePeerAddInterval
		if maxLanes > stripePeerMaxLanes {
			maxLanes = stripePeerMaxLanes
		}
	}
	addDue := !gateEngaged && !t.highSince.IsZero() &&
		now.Sub(t.highSince) >= sustain &&
		now.Sub(t.lastAddAt) >= interval &&
		t.laneCount() < maxLanes
	removeDue := !udpActive &&
		t.nonWarmLaneCount() > 0 &&
		!t.clearSince.IsZero() &&
		now.Sub(t.clearSince) >= stripeClearSustain
	if addDue {
		t.lastAddAt = now
	}
	if removeDue {
		t.lastRemoveAt = now
	}
	t.ctrlMu.Unlock()

	t.ctrlMu.Lock()
	rebaseline := t.rebaselinePending
	t.rebaselinePending = false
	t.ctrlMu.Unlock()
	if rebaseline {
		t.recordEvent("re-baseline: persistent congestion became the new normal (gauge pinned ≥0.95 for %v), baseline rebuilt from current EMA", stripeBaselineWindow)
	}

	if addDue {
		stripeID, tr, err := t.cfg.dialLane()
		if err != nil || tr == nil {
			if err != nil {
				util.LogModuleInfo("p2p", "[STRIPE] controller lane dial failed: %v", err)
			}
		} else {
			if !t.attachLane(stripeID, tr) {
				tr.Close()
			}
			util.LogModuleInfo("p2p", "[STRIPE] add lane stripeID=%d gauge=%.2f peerGauge=%d peerTriggered=%v lanes=%d/%d", stripeID, t.currentGauge(), t.peerGauge.Load(), peerHigh, t.laneCount(), stripeMaxLanes)
			t.recordEvent("add lane stripeID=%d: gauge=%.2f peerGauge=%d peerTriggered=%v ≥ %.2f sustained %v, lanes now %d/%d (udpActive=%v)",
				stripeID, t.currentGauge(), t.peerGauge.Load(), peerHigh, stripeGaugeHighWatermark, sustain, t.laneCount(), maxLanes, udpActive)
		}
	}
	if t.laneCount() > 0 && now.Sub(t.lastDiagAt) >= 30*time.Second {
		t.lastDiagAt = now
		util.LogModuleInfo("p2p", "[STRIPE] diag lanes=%d gauge=%.2f high=%v gate=%v", t.laneCount(), t.currentGauge(), high, gateEngaged)
	}
	if removeDue {
		lanes := t.snapshotLanes()
		// Newest controller lane first (§2.3); warm lanes are never victims.
		var victim *stripeLane
		for i := len(lanes) - 1; i >= 0; i-- {
			if !lanes[i].warm {
				victim = lanes[i]
				break
			}
		}
		if victim != nil {
			t.removeLane(victim)
			t.recordEvent("remove lane stripeID=%d: gauge < %.2f sustained %v (udpActive=%v)",
				victim.id, stripeGaugeHighWatermark, stripeClearSustain, udpActive)
		}
	}

	// Degradation invalidation (§3.3): a lane whose probes show sustained
	// atrocious quality is removed proactively; its affinity flows rehash
	// across the survivors on the next SendBatch.
	for _, l := range t.snapshotLanes() {
		l.probe.mu.Lock()
		sent := l.probe.sent
		srtt := l.probe.srtt
		loss := 0.0
		if sent > 0 {
			loss = float64(l.probe.lost) / float64(sent)
		}
		l.probe.mu.Unlock()
		if sent >= stripeLaneMinProbes && (loss >= stripeLaneBadLoss || (srtt > 0 && srtt >= stripeLaneBadSRTT)) {
			t.recordEvent("remove lane stripeID=%d: degraded (srtt=%v loss=%.0f%% over %d probes), affinity flows rehash",
				l.id, srtt, loss*100, sent)
			t.removeLane(l)
		}
	}
}

// tuneKernelBacklog keeps the carrier's send-buffer/kernel backlog near
// 2×BDP: small on slow links (bounded interactive latency), large on fast
// links (no throughput ceiling). The platform floor is 64KB, baseRTT is
// clamped to a plausible carrier RTT, growth is immediate and shrink is slow
// (see computeAdaptiveLowat). No per-flow state; values live on the transport.
const (
	lowatFloor       = 64 << 10
	lowatCeil        = 512 << 10
	lowatMinBaseRTT  = 10 * time.Millisecond
	lowatShrinkAfter = 3 * time.Second
)

// computeAdaptiveLowat applies the growth/shrink policy. Growth is immediate;
// shrink only after the target has stayed below half the current cap for
// lowatShrinkAfter, then by 25% per tick. This prevents the 16↔184KB
// oscillation observed when a burst briefly lowers the measured rate.
func computeAdaptiveLowat(target, current int, lowSince, now time.Time) (int, time.Time) {
	if target < lowatFloor {
		target = lowatFloor
	}
	if target > lowatCeil {
		target = lowatCeil
	}
	if current == 0 {
		return target, time.Time{}
	}
	if target > current+(8<<10) {
		return target, time.Time{}
	}
	if target < current-(8<<10) {
		if lowSince.IsZero() {
			lowSince = now
		}
		if now.Sub(lowSince) < lowatShrinkAfter {
			return current, lowSince
		}
		next := current - current/4
		if next < target {
			next = target
		}
		if next < lowatFloor {
			next = lowatFloor
		}
		return next, now
	}
	return current, time.Time{}
}

func (t *stripeTransport) tuneKernelBacklog(now time.Time) {
	// Explicit lab override: keep the operator-provided value fixed so A/B
	// tests are deterministic. Production never sets this.
	if os.Getenv("PHAETHON_LAB") == "1" && os.Getenv("PHAETHON_P2P_LOWAT") != "" {
		return
	}
	snap := t.primaryFlow.snapshot()
	rate := snap.rate
	srtt := snap.srtt
	minRTT := snap.minRTT
	tx := snap.tx
	// Data may live on dynamic lanes, not the primary flow. Aggregate their tx
	// and quality so the tuner does not sit at rate=0.
	for _, l := range t.snapshotLanes() {
		ls := l.flow.snapshot()
		tx += ls.tx
		if ls.rate > rate {
			rate = ls.rate
			srtt = ls.srtt
			minRTT = ls.minRTT
		}
	}
	advanced := tx > t.lowatLastTx
	if rate <= 0 && !t.lowatLastAt.IsZero() {
		dt := now.Sub(t.lowatLastAt).Seconds()
		if dt > 0 && advanced {
			rate = float64(tx-t.lowatLastTx) / dt
		}
	}
	t.lowatLastTx = tx
	t.lowatLastAt = now
	// Size the queue from the propagation baseline, not the ack-derived srtt
	// (under a full queue srtt converges to queueing RTT, a self-amplifying
	// bufferbloat loop). A 1ms inner-flow minRTT must not collapse the window;
	// clamp it to a plausible carrier RTT.
	baseRTT := minRTT
	if baseRTT <= 0 {
		baseRTT = srtt
	}
	if baseRTT < lowatMinBaseRTT {
		baseRTT = lowatMinBaseRTT
	}
	if rate <= 0 {
		return
	}
	// Cold-start hold: keep the platform floor for the first seconds of a
	// burst so an oversized initial window cannot overshoot a shallow buffer.
	if !t.burstAt.IsZero() && now.Sub(t.burstAt) < stripeLowatWarmup {
		return
	}
	target := int(2 * rate * baseRTT.Seconds())
	next, lowSince := computeAdaptiveLowat(target, t.lastLowat, t.lowatLowSince, now)
	t.lowatLowSince = lowSince
	if t.lastLowat != 0 && next == t.lastLowat {
		return
	}
	if t.setLowatAll(next) {
		t.lastLowat = next
		util.LogModuleInfo("p2p", "[LANE-LOWAT] adaptive %dKB rate=%.2fMB/s baseRTT=%v srtt=%v target=%dKB",
			next>>10, rate/1e6, baseRTT.Round(time.Millisecond), srtt.Round(time.Millisecond), target>>10)
	}
}

// setLowatAll applies one cap to the primary and every dynamic lane. Warm
// lanes are created before the first rate sample, so without this they would
// stay at the platform floor forever.
func (t *stripeTransport) setLowatAll(n int) bool {
	applied := false
	if tuner, ok := t.base.(frame.KernelBacklogTuner); ok && tuner.SetKernelBacklogLimit(n) {
		applied = true
	}
	for _, l := range t.snapshotLanes() {
		if tuner, ok := l.transport.(frame.KernelBacklogTuner); ok && tuner.SetKernelBacklogLimit(n) {
			applied = true
		}
	}
	return applied
}

// updateLanePacers feeds the UDP leg's measured delivery rate to its pacer.
// The rate comes from the leg's own ack flow (laneIDUDPLeg): a windowed max of
// peer-reported rx deltas, so the pacer cannot ratchet itself down and still
// drains after a real capacity drop. PHAETHON_LEG_PACE_OFF / the admin switch
// parks the pacer.
func (t *stripeTransport) updateLanePacers() {
	rate := 0.0
	if LanePacingEnabled() {
		s := t.legFlow.snapshot()
		rate = s.paceRate
		if rate <= 0 {
			rate = s.rate
		}
	}
	if t.cfg.onLegPace != nil {
		t.cfg.onLegPace(rate)
	}
}

// probeTick sends one PingInfo probe per lane and ages out expired ones as
// losses. Probes ride the lane queue (never write the lane transport
// directly — the lane writer is the only writer, §1.5).
func (t *stripeTransport) probeTick() {
	now := time.Now()
	stallLimit := laneStallLimit()
	var stalled []*stripeLane
	for _, l := range t.snapshotLanes() {
		l.probe.mu.Lock()
		if stallLimit > 0 {
			ref := l.probe.lastPongAt
			if ref.IsZero() {
				ref = l.probe.firstProbeAt
			}
			if !ref.IsZero() && now.Sub(ref) > stallLimit {
				l.probe.mu.Unlock()
				stalled = append(stalled, l)
				continue
			}
		}
		for seq, at := range l.probe.outstanding {
			if now.Sub(at) > stripeProbeTimeout {
				delete(l.probe.outstanding, seq)
				l.probe.lost++
			}
		}
		l.probe.nextSeq++
		seq := l.probe.nextSeq
		l.probe.outstanding[seq] = now
		l.probe.sent++
		if l.probe.firstProbeAt.IsZero() {
			l.probe.firstProbeAt = now
		}
		l.probe.mu.Unlock()

		data, err := json.Marshal(PingInfo{Timestamp: now.UnixNano(), Seq: seq})
		if err != nil {
			continue
		}
		select {
		case l.queue <- []frame.Frame{{Type: frame.FrameLinkPing, Payload: data}}:
		case <-l.done:
		case <-t.closed:
		default:
			// Queue full: skip this probe and un-count it.
			l.probe.mu.Lock()
			delete(l.probe.outstanding, seq)
			l.probe.sent--
			l.probe.mu.Unlock()
		}
	}
	for _, l := range stalled {
		util.LogModuleWarn("p2p", "[STRIPE] lane %d stalled: no pong for >%v (likely inbound HOL), removing", l.id, stallLimit)
		t.removeLane(l)
	}
}

func (t *stripeTransport) currentGauge() float64 {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	return t.gauge
}

// snapshotEvents returns the controller event ring buffer (oldest first).
func (t *stripeTransport) snapshotEvents() []string {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	return append([]string(nil), t.events...)
}

// recordEvent appends one verbatim controller reason to the ring buffer and
// mirrors it to the log (task 2.5).
func (t *stripeTransport) recordEvent(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	util.LogModuleInfo("p2p", "[STRIPE] %s", msg)
	t.ctrlMu.Lock()
	t.events = append(t.events, msg)
	if len(t.events) > stripeEventRingCap {
		copy(t.events, t.events[len(t.events)-stripeEventRingCap:])
		t.events = t.events[:stripeEventRingCap]
	}
	t.ctrlMu.Unlock()
}

// --- introspection for admin ---

// transportForm returns the admin badge value (design §7): "tcp" with no
// dynamic lanes, "tcp+stripe×N" once lanes attach.
func (t *stripeTransport) transportForm() string {
	n := t.laneCount()
	if n == 0 {
		return "tcp"
	}
	return fmt.Sprintf("tcp+stripe×%d", n)
}

// snapshotInfo returns per-lane observability rows for the admin API
// (design §7). Rendezvous is stateless — there is no affinity table to
// size, lanes carry their own flow population implicitly.
func (t *stripeTransport) snapshotInfo() []StripeInfo {
	lanes := t.snapshotLanes()
	infos := make([]StripeInfo, 0, len(lanes))
	for _, l := range lanes {
		l.probe.mu.Lock()
		srtt := l.probe.srtt
		sent, lost := l.probe.sent, l.probe.lost
		l.probe.mu.Unlock()
		loss := 0.0
		if sent > 0 {
			loss = float64(lost) / float64(sent)
		}
		infos = append(infos, StripeInfo{
			LaneID:     l.id,
			SRTTMs:     float64(srtt) / float64(time.Millisecond),
			LossRate:   loss,
			Weight:     l.currentWeight(),
			FramesSent: l.framesSent.Load(),
			BytesSent:  l.bytesSent.Load(),
		})
	}
	return infos
}

func (t *stripeTransport) Close() error {
	t.closeOnce.Do(func() {
		close(t.closed)
		for _, l := range t.snapshotLanes() {
			l.close()
			l.transport.Close()
		}
		t.mu.Lock()
		t.lanes = nil
		t.mu.Unlock()
		t.base.Close()
	})
	return nil
}

// KernelBacklogLimited delegates the carrier capability so peerWriteLoop can
// disable the peer-wide credit gate when the transport has real backpressure.
func (t *stripeTransport) KernelBacklogLimited() bool {
	if kb, ok := t.base.(frame.KernelBacklogLimited); ok {
		return kb.KernelBacklogLimited()
	}
	return false
}

// WriteBatchMaxBytes delegates the carrier's chunk size, if any.
func (t *stripeTransport) WriteBatchMaxBytes() int64 {
	if s, ok := t.base.(writeBatchSizer); ok {
		if v := s.WriteBatchMaxBytes(); v > 0 {
			return v
		}
	}
	return defaultWriteBatchBytes
}

func (t *stripeTransport) CarrierRetransStats() (uint64, uint64, bool) {
	return frame.TransportCarrierStats(t.base)
}

// SetKernelBacklogLimit delegates adaptive TCP_NOTSENT_LOWAT tuning.
func (t *stripeTransport) SetKernelBacklogLimit(n int) bool {
	if tuner, ok := t.base.(frame.KernelBacklogTuner); ok {
		return tuner.SetKernelBacklogLimit(n)
	}
	return false
}
