package p2p

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"phaethon/frame"
	"phaethon/util"
)

// errMeshLegQueueFull marks a passive-side outbound queue that no GET consumer
// has drained yet. Datagram semantics: the frame is dropped, never blocking.
var errMeshLegQueueFull = errors.New("mesh leg outbound queue full")

// meshLegTransport overlays an optional MESH data leg on the BIND base
// (docs/plans/htunnel-p2p-control-data-planes.md §3.2, v2.5). It mirrors
// udpLegTransport:
//   - Send/SendBatch route gossip and pong to the base unconditionally; pings
//     ride the leg while the active side is probing/active, mesh data only
//     once the leg is confirmed active (passive: while leg inbound is fresh).
//     A leg write failure is a drop and a fallback signal, never a session
//     error.
//   - A pong matching a ping that left on the leg is the only health evidence:
//     it comes back over BIND, so losing the leg can never be the only reason
//     the session stops hearing pongs.
//   - Recv merges base and leg inbound, control frames first.
//   - The active side runs the FSM; the passive side is stateless and only
//     routes data to the carrier attached by the HTTP handler.
//
// The carrier is a plain frame.FrameTransport: Send = toward the peer, Recv =
// from the peer. The active side gets it from the dialer's X-L POST/GET set;
// the passive side from the HTTP handler (POST pushes inbound, GET drains
// outbound).
type meshLegTransport struct {
	base   frame.FrameTransport
	active bool
	fsm    *meshLegFSM // active side only

	fsmMu sync.Mutex // guards fsm

	carrierMu    sync.Mutex
	carrier      frame.FrameTransport
	carrierEpoch uint64
	openFn       func(seq uint16, generation uint64) (frame.FrameTransport, error)
	udpActiveFn  func() bool

	ctrlCh chan legRecvResult
	dataCh chan legRecvResult
	legCh  chan legRecvResult

	closed    chan struct{}
	closeOnce sync.Once

	legDrops uint64 // atomic
	legIn    uint64 // atomic
	legOut   uint64 // atomic

	// lastLegInNano is the last inbound leg frame on the passive side. The
	// passive side has no FSM: it routes data onto the leg only while the leg
	// has delivered something within K (design §3.6), so a leg whose client
	// stopped polling drains back to BIND instead of black-holing frames.
	lastLegInNano atomic.Int64

	// probes tracks the seq of pings that actually left on the MESH leg and are
	// still awaiting a matching pong. Only these pongs count as leg health
	// evidence — an old/in-flight pong from a BIND ping must not confirm a leg
	// that never delivered anything (design §5 slice 4).
	probeMu sync.Mutex
	probes  map[uint32]time.Time

	// writeSeq is the X-S sequence source handed to the dialer. It is scoped to
	// the link, not to one X-L request set: the passive reorder buffer survives
	// an active-side reconnect, so numbering must keep climbing across reopens.
	writeSeq atomic.Uint64

	// generation names the X-L request set (one per carrier open). The passive
	// side resets its X-S base on a change, so a reopened request set starts
	// delivering at once instead of waiting out the previous set's hole.
	generation atomic.Uint64

	// lastReqNano is the last X-L request arrival on the passive side. It
	// bounds how long a carrier can outlive its client: once the active side
	// falls back it stops GET/POST, and the passive leg must return to BIND
	// instead of black-holing frames into an undrained out queue.
	lastReqNano atomic.Int64
}

// passiveMeshIdleTimeout must exceed the client's GET long-poll wait (20s)
// plus slack, so normal polling never trips it. It must also stay well under
// the session's 60s hard-liveness ceiling: until the carrier is reaped the
// passive side keeps sending pings/pongs into a dead leg, and the active side
// would otherwise tear the whole session down.
const passiveMeshIdleTimeout = 30 * time.Second

// meshLegProbeTTL bounds how long an outstanding leg probe is remembered. A
// pong older than this cannot belong to a live probe; forgetting it keeps the
// map small and prevents a very late ack from confirming the leg.
const meshLegProbeTTL = 10 * time.Second

func newMeshLegTransport(base frame.FrameTransport, active, enabled bool) *meshLegTransport {
	t := &meshLegTransport{
		base:   base,
		active: active,
		ctrlCh: make(chan legRecvResult, 16),
		dataCh: make(chan legRecvResult, 64),
		legCh:  make(chan legRecvResult, 256),
		closed: make(chan struct{}),
		probes: make(map[uint32]time.Time),
	}
	if active {
		t.fsm = newMeshLegFSM(enabled, udpLegTimings{})
	}
	go t.baseReadLoop()
	go t.tickLoop()
	return t
}

func (t *meshLegTransport) String() string { return "mesh-leg" }

// WriteBatchMaxBytes reports the MESH leg chunk size so peerWriteLoop fills one
// dispatch batch (passive GET body) / POST body (active) per write burst
// instead of splitting it into several smaller bodies.
func (t *meshLegTransport) WriteBatchMaxBytes() int64 { return meshLegDispatchMaxBytes }

// KernelBacklogLimited: the MESH leg rides an HTTP/TCP carrier, so the peer
// credit gate follows the base's behaviour.
func (t *meshLegTransport) KernelBacklogLimited() bool {
	if kb, ok := t.base.(frame.KernelBacklogLimited); ok {
		return kb.KernelBacklogLimited()
	}
	return false
}

func (t *meshLegTransport) CarrierRetransStats() (uint64, uint64, bool) {
	return frame.TransportCarrierStats(t.base)
}

func (t *meshLegTransport) SetKernelBacklogLimit(n int) bool {
	if tuner, ok := t.base.(frame.KernelBacklogTuner); ok {
		return tuner.SetKernelBacklogLimit(n)
	}
	return false
}

// nextWriteSeq yields the next X-S sequence for the active leg. Link-scoped so
// a reopened request set continues past what the passive side already buffered.
func (t *meshLegTransport) nextWriteSeq() uint64 {
	return t.writeSeq.Add(1)
}

// nextGeneration names a new X-L request set. Link-scoped so the passive side
// sees a change whenever the active carrier is reopened.
func (t *meshLegTransport) nextGeneration() uint64 {
	return t.generation.Add(1)
}

// SetDialer installs the active side's X-L request-set factory. seq is the
// peer's link Seq learned from gossip; no HEAD or token exchange happens here.
func (t *meshLegTransport) SetDialer(fn func(seq uint16, generation uint64) (frame.FrameTransport, error)) {
	t.carrierMu.Lock()
	t.openFn = fn
	t.carrierMu.Unlock()
}

// SetCarrier installs a ready carrier (passive side, or tests).
func (t *meshLegTransport) SetCarrier(c frame.FrameTransport) {
	t.carrierMu.Lock()
	old := t.carrier
	t.carrier = c
	t.carrierEpoch++
	t.carrierMu.Unlock()
	if old != nil && old != c {
		old.Close()
	}
	if c != nil {
		go t.carrierReadLoop(c)
	}
}

// EnsurePassiveCarrier lazily creates the server-side endpoint and returns it
// so the HTTP handler can push POST bodies and drain GET bodies. Idempotent.
func (t *meshLegTransport) EnsurePassiveCarrier() *passiveMeshLegCarrier {
	t.carrierMu.Lock()
	if c, ok := t.carrier.(*passiveMeshLegCarrier); ok {
		t.carrierMu.Unlock()
		t.touch()
		return c
	}
	c := newPassiveMeshLegCarrier()
	old := t.carrier
	t.carrier = c
	t.carrierEpoch++
	// A new carrier has no delivery evidence yet; the old stamp must not make
	// it look healthy before the first inbound frame.
	t.lastLegInNano.Store(0)
	t.carrierMu.Unlock()
	if old != nil {
		old.Close()
	}
	t.touch()
	go t.carrierReadLoop(c)
	return c
}

// touch records X-L request activity (passive liveness).
func (t *meshLegTransport) touch() {
	t.lastReqNano.Store(time.Now().UnixNano())
}

// reapIdlePassive closes a passive carrier whose client stopped polling, so
// the data path returns to the BIND base instead of queueing into the void.
func (t *meshLegTransport) reapIdlePassive(now time.Time) {
	last := t.lastReqNano.Load()
	if last == 0 || now.Sub(time.Unix(0, last)) < passiveMeshIdleTimeout {
		return
	}
	t.carrierMu.Lock()
	c := t.carrier
	if _, ok := c.(*passiveMeshLegCarrier); !ok {
		t.carrierMu.Unlock()
		return
	}
	t.carrier = nil
	t.carrierEpoch++
	t.lastReqNano.Store(0)
	t.carrierMu.Unlock()
	c.Close()
	util.LogModuleInfo("p2p", "[MESH-LEG] passive idle timeout, fell back to BIND")
}

// OnPeerGossip feeds the peer's mesh bit and link Seq (active side).
func (t *meshLegTransport) OnPeerGossip(peerMesh bool, remoteSeq uint16) {
	if t.fsm == nil {
		return
	}
	t.fsmMu.Lock()
	acts := t.fsm.OnPeerGossip(time.Now(), peerMesh, remoteSeq)
	t.fsmMu.Unlock()
	t.executeActions(acts)
}

// SetUDPActiveSource installs the UDP leg state poll queried once per tick, so
// MESH never competes with an active UDP leg.
func (t *meshLegTransport) SetUDPActiveSource(fn func() bool) {
	t.carrierMu.Lock()
	t.udpActiveFn = fn
	t.carrierMu.Unlock()
}

// SetUDPActive suppresses the MESH leg while the UDP leg carries data.
func (t *meshLegTransport) SetUDPActive(udpActive bool) {
	if t.fsm == nil {
		return
	}
	t.fsmMu.Lock()
	acts := t.fsm.OnUDPActive(time.Now(), udpActive)
	t.fsmMu.Unlock()
	t.executeActions(acts)
}

// SetEnabled flips whether this base can carry the leg (BIND base = true).
func (t *meshLegTransport) SetEnabled(enabled bool) {
	if t.fsm == nil {
		return
	}
	t.fsmMu.Lock()
	acts := t.fsm.SetEnabled(time.Now(), enabled)
	t.fsmMu.Unlock()
	t.executeActions(acts)
}

// --- send path ---

// Send routes per frame type (design §3.2 / v2.5):
//   - gossip and pong always ride the BIND base. pong is the out-of-band probe
//     ack; keeping it off the leg means a broken leg can never be the only
//     reason a session stops hearing pongs (the original death loop).
//   - ping rides the MESH leg only while probing/active on the active side; a
//     ping put on the leg is recorded so its BIND pong can confirm the leg.
//   - mesh data rides the MESH leg only once it is confirmed active.
func (t *meshLegTransport) Send(frameType byte, payload []byte, isControl bool) error {
	switch frameType {
	case frame.FrameGossip, frame.FrameLinkPong:
		return t.base.Send(frameType, payload, isControl)
	case frame.FrameLinkPing:
		if t.routeProbeViaMesh() {
			t.sendLegProbe(frameType, payload)
			return nil
		}
	case frame.FrameMeshPacket:
		if t.routeDataViaMesh() {
			t.sendLeg(frameType, payload)
			return nil
		}
	}
	return t.base.Send(frameType, payload, isControl)
}

func (t *meshLegTransport) SendBatch(frames []frame.Frame) error {
	if len(frames) == 0 {
		return nil
	}
	var baseBatch []frame.Frame
	for _, f := range frames {
		switch f.Type {
		case frame.FrameLinkPing:
			if t.routeProbeViaMesh() {
				t.sendLegProbe(f.Type, f.Payload)
				continue
			}
		case frame.FrameMeshPacket:
			if t.routeDataViaMesh() {
				t.sendLeg(f.Type, f.Payload)
				continue
			}
		}
		baseBatch = append(baseBatch, f)
	}
	if len(baseBatch) > 0 {
		return t.base.SendBatch(baseBatch)
	}
	return nil
}

// sendLegProbe puts a ping on the leg and records its seq. The record happens
// before the write so a fast pong can never arrive unmatched; it is removed
// again if the write fails outright or no carrier is attached.
func (t *meshLegTransport) sendLegProbe(frameType byte, payload []byte) {
	seq, tracked := meshPingSeq(payload)
	if tracked {
		t.recordLegProbe(seq)
	}
	t.carrierMu.Lock()
	c := t.carrier
	t.carrierMu.Unlock()
	if c == nil {
		if tracked {
			t.dropLegProbe(seq)
		}
		return
	}
	if err := c.Send(frameType, payload, false); err != nil {
		atomic.AddUint64(&t.legDrops, 1)
		util.LogModuleDebug("p2p", "[MESH-LEG] ping write drop: %v", err)
		if tracked {
			t.dropLegProbe(seq)
		}
		t.feedResult(false)
		return
	}
	atomic.AddUint64(&t.legOut, 1)
}

func (t *meshLegTransport) sendLeg(frameType byte, payload []byte) {
	t.carrierMu.Lock()
	c := t.carrier
	t.carrierMu.Unlock()
	if c == nil {
		return
	}
	if err := c.Send(frameType, payload, false); err != nil {
		atomic.AddUint64(&t.legDrops, 1)
		util.LogModuleDebug("p2p", "[MESH-LEG] write drop: %v", err)
		t.feedResult(false)
		return
	}
	atomic.AddUint64(&t.legOut, 1)
}

// routeDataViaMesh decides whether a mesh data frame leaves on the leg. The
// active side needs a confirmed (active) leg; the passive side has no FSM and
// only checks that the leg has delivered traffic within K.
func (t *meshLegTransport) routeDataViaMesh() bool {
	t.carrierMu.Lock()
	hasCarrier := t.carrier != nil
	t.carrierMu.Unlock()
	if !hasCarrier {
		return false
	}
	if !t.active {
		return t.passiveLegHealthy()
	}
	t.fsmMu.Lock()
	defer t.fsmMu.Unlock()
	return t.fsm.RouteDataViaMesh()
}

// routeProbeViaMesh decides whether a session ping leaves on the leg. Only the
// active side probes, and only while the leg is being established or confirmed.
func (t *meshLegTransport) routeProbeViaMesh() bool {
	if t.fsm == nil {
		return false
	}
	t.carrierMu.Lock()
	hasCarrier := t.carrier != nil
	t.carrierMu.Unlock()
	if !hasCarrier {
		return false
	}
	t.fsmMu.Lock()
	defer t.fsmMu.Unlock()
	return t.fsm.RouteProbeViaMesh()
}

// passiveLegHealthy reports whether the passive leg delivered a frame within K.
// Without a recent inbound frame the leg is unproven or stale, so data stays on
// BIND (design §3.6).
func (t *meshLegTransport) passiveLegHealthy() bool {
	last := t.lastLegInNano.Load()
	if last == 0 {
		return false
	}
	return time.Since(time.Unix(0, last)) <= defaultMeshLegTimings.refluxTimeout
}

// meshPingSeq extracts the sequence from a ping/pong payload. Session probes
// always carry PingInfo; anything else is forwarded untracked.
func meshPingSeq(payload []byte) (uint32, bool) {
	var p PingInfo
	if err := json.Unmarshal(payload, &p); err != nil {
		return 0, false
	}
	return p.Seq, true
}

func (t *meshLegTransport) recordLegProbe(seq uint32) {
	now := time.Now()
	t.probeMu.Lock()
	if len(t.probes) >= 64 {
		for s, at := range t.probes {
			if now.Sub(at) > meshLegProbeTTL {
				delete(t.probes, s)
			}
		}
	}
	t.probes[seq] = now
	t.probeMu.Unlock()
}

func (t *meshLegTransport) dropLegProbe(seq uint32) {
	t.probeMu.Lock()
	delete(t.probes, seq)
	t.probeMu.Unlock()
}

// takeLegProbe consumes a matching outstanding probe. False means the pong
// belongs to a BIND ping, a stale probe, or an already-acked one.
func (t *meshLegTransport) takeLegProbe(seq uint32) bool {
	t.probeMu.Lock()
	defer t.probeMu.Unlock()
	at, ok := t.probes[seq]
	if !ok {
		return false
	}
	delete(t.probes, seq)
	return time.Since(at) <= meshLegProbeTTL
}

func (t *meshLegTransport) feedResult(ok bool) {
	if t.fsm == nil {
		return
	}
	t.fsmMu.Lock()
	acts := t.fsm.OnRequestResult(time.Now(), ok)
	t.fsmMu.Unlock()
	t.executeActions(acts)
}

func (t *meshLegTransport) fsmRemoteSeq() uint16 {
	t.fsmMu.Lock()
	defer t.fsmMu.Unlock()
	return t.fsm.RemoteSeq()
}

// --- carrier lifecycle ---

func (t *meshLegTransport) executeActions(acts []meshLegAction) {
	for _, a := range acts {
		switch a {
		case meshActOpen:
			t.openCarrier()
		case meshActClose:
			t.closeCarrier()
		}
	}
}

func (t *meshLegTransport) openCarrier() {
	if !t.active {
		return
	}
	t.carrierMu.Lock()
	if t.carrier != nil || t.openFn == nil {
		t.carrierMu.Unlock()
		return
	}
	openFn := t.openFn
	epoch := t.carrierEpoch
	t.carrierMu.Unlock()

	seq := t.fsmRemoteSeq()
	if seq == 0 {
		return
	}
	generation := t.nextGeneration()
	go func() {
		c, err := openFn(seq, generation)
		if err != nil {
			util.LogModuleInfo("p2p", "[MESH-LEG] open seq=%d failed: %v", seq, err)
			t.feedResult(false)
			return
		}
		t.carrierMu.Lock()
		if t.carrierEpoch != epoch {
			t.carrierMu.Unlock()
			c.Close() // a fallback raced the dial
			return
		}
		t.carrier = c
		t.carrierMu.Unlock()
		util.LogModuleInfo("p2p", "[MESH-LEG] active seq=%d", seq)
		go t.carrierReadLoop(c)
	}()
}

func (t *meshLegTransport) closeCarrier() {
	t.carrierMu.Lock()
	c := t.carrier
	t.carrier = nil
	t.carrierEpoch++
	t.carrierMu.Unlock()
	// Outstanding probes died with the carrier; a late pong must not confirm
	// the next attempt.
	t.clearLegProbes()
	if c != nil {
		c.Close()
	}
}

func (t *meshLegTransport) clearLegProbes() {
	t.probeMu.Lock()
	clear(t.probes)
	t.probeMu.Unlock()
}

func (t *meshLegTransport) isCurrentCarrier(c frame.FrameTransport) bool {
	t.carrierMu.Lock()
	defer t.carrierMu.Unlock()
	return t.carrier == c
}

// --- recv path ---

func (t *meshLegTransport) Recv() (byte, []byte, error) {
	ft, payload, err := t.recvMerged()
	if err == nil && ft == frame.FrameLinkPong {
		t.notePong(payload)
	}
	return ft, payload, err
}

func (t *meshLegTransport) recvMerged() (byte, []byte, error) {
	select {
	case r := <-t.ctrlCh:
		return r.frameType, r.payload, r.err
	default:
	}
	select {
	case r := <-t.ctrlCh:
		return r.frameType, r.payload, r.err
	case r := <-t.dataCh:
		return r.frameType, r.payload, r.err
	case r := <-t.legCh:
		return r.frameType, r.payload, r.err
	case <-t.closed:
		return 0, nil, io.ErrClosedPipe
	}
}

// notePong feeds a matching pong back to the FSM as leg health evidence. A
// pong only counts if it answers a ping that actually left on the leg, which is
// why unmatched pongs (BIND pings, stale probes) are ignored here.
func (t *meshLegTransport) notePong(payload []byte) {
	if t.fsm == nil {
		return
	}
	seq, ok := meshPingSeq(payload)
	if !ok || !t.takeLegProbe(seq) {
		return
	}
	t.fsmMu.Lock()
	acts := t.fsm.OnProbeAck(time.Now())
	t.fsmMu.Unlock()
	t.executeActions(acts)
	util.LogModuleDebug("p2p", "[MESH-LEG] probe ack seq=%d phase=%s", seq, t.LegPhase())
}

func (t *meshLegTransport) baseReadLoop() {
	for {
		ft, payload, err := t.base.Recv()
		if err != nil {
			select {
			case t.ctrlCh <- legRecvResult{err: err}:
			case <-t.closed:
			}
			return
		}
		ch := t.dataCh
		if ft != frame.FrameMeshPacket {
			ch = t.ctrlCh
		}
		select {
		case ch <- legRecvResult{frameType: ft, payload: payload}:
		case <-t.closed:
			return
		}
	}
}

func (t *meshLegTransport) carrierReadLoop(c frame.FrameTransport) {
	for {
		ft, payload, err := c.Recv()
		if err != nil {
			if t.isCurrentCarrier(c) {
				t.feedResult(false)
			}
			return
		}
		atomic.AddUint64(&t.legIn, 1)
		t.lastLegInNano.Store(time.Now().UnixNano())
		ch := t.legCh
		if ft != frame.FrameMeshPacket && ft != frame.FrameLinkPing && ft != frame.FrameLinkPong {
			ch = t.ctrlCh
		}
		pkt := make([]byte, len(payload))
		copy(pkt, payload)
		select {
		case ch <- legRecvResult{frameType: ft, payload: pkt}:
		case <-t.closed:
			return
		default:
			atomic.AddUint64(&t.legDrops, 1)
		}
	}
}

// tickLoop drives the active-side FSM timers (K reflux, R retry) and the
// passive-side idle reaper.
func (t *meshLegTransport) tickLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-t.closed:
			return
		case now := <-ticker.C:
			if t.fsm == nil {
				t.reapIdlePassive(now)
				continue
			}
			t.carrierMu.Lock()
			udpFn := t.udpActiveFn
			t.carrierMu.Unlock()
			if udpFn != nil {
				t.SetUDPActive(udpFn())
			}
			t.fsmMu.Lock()
			acts := t.fsm.Tick(now)
			t.fsmMu.Unlock()
			t.executeActions(acts)
		}
	}
}

// --- introspection ---

// transportForm returns the admin badge: "mesh" while the leg carries traffic,
// "tcp" when it exists but has fallen back.
func (t *meshLegTransport) transportForm() string {
	if t.routeDataViaMesh() {
		return "mesh"
	}
	return "tcp"
}

// LegPhase returns the FSM phase for admin diagnostics (passive has none).
func (t *meshLegTransport) LegPhase() string {
	if t.fsm == nil {
		return "passive"
	}
	t.fsmMu.Lock()
	defer t.fsmMu.Unlock()
	return t.fsm.Phase().String()
}

// LegSeq returns the peer Seq this leg is addressed to.
func (t *meshLegTransport) LegSeq() uint16 {
	if t.fsm == nil {
		return 0
	}
	return t.fsmRemoteSeq()
}

func (t *meshLegTransport) LegCounters() (uint64, uint64, uint64) {
	return atomic.LoadUint64(&t.legIn), atomic.LoadUint64(&t.legOut), atomic.LoadUint64(&t.legDrops)
}

func (t *meshLegTransport) LegDrops() uint64 { return atomic.LoadUint64(&t.legDrops) }

func (t *meshLegTransport) Close() error {
	t.closeOnce.Do(func() {
		close(t.closed)
		t.base.Close()
		t.closeCarrier()
	})
	return nil
}

// passiveMeshLegCarrier is the server-side MESH leg endpoint. The HTTP handler
// pushes POST bodies via PushBatch and drains GET bodies from Outbound.
// Send/Recv implement frame.FrameTransport so meshLegTransport can wrap it
// like any other leg.
//
// POSTs arrive concurrently and can overtake each other on the wire, so each
// batch carries the client's write sequence (X-S). A single delivery goroutine
// restores write order; the inner TCP treats a reordered batch as loss, which
// is why this is not optional.
type passiveMeshLegCarrier struct {
	in     chan legRecvResult
	out    chan frame.Frame
	closed chan struct{}
	once   sync.Once

	postMu      sync.Mutex
	postGen     uint64
	postNext    uint64
	postPending map[uint64][]frame.Frame
	postBytes   int
	postGapAt   time.Time
	postWake    chan struct{}

	// dispatchSeq numbers GET batches in true dequeue order. Only dispatchLoop
	// assigns it, so X-B follows production order even with several GET loops.
	dispatchSeq uint64 // atomic, dispatchLoop only
	// dequeuedSeq counts batches handed to a GET (or dropped as retired). The
	// gap dispatchSeq-dequeuedSeq is the queued work the client should open GET
	// loops for; it is reported as X-N on every GET response.
	dequeuedSeq uint64 // atomic, nextBatch only

	// getMu guards the GET request-set state. Each request set gets its own
	// batch channel and retirement signal, so an in-flight GET of a previous set
	// can never consume a batch meant for the new one. getBase is the first X-B
	// the current set will deliver (carried-over batches can predate the next
	// sequence); the client adopts it via X-B0 as its exact reorder base.
	getMu     sync.Mutex
	getGen    uint64
	getBase   uint64
	getCh     chan meshLegDispatch
	getRetire chan struct{}
	// pendingSeq is the X-B of the batch deliver is currently handing over. It
	// may land in a channel that a switch is draining, so the new base must
	// include it; 0 means no hand-off is in flight.
	pendingSeq uint64
	// getDrained is the highest X-B the last generation switch moved out of the
	// retired channel. deliver compares its batch against it to tell "already
	// carried by the switch" from "left behind, must re-hand".
	getDrained uint64
}

// meshLegRetiredCh is an already-closed signal used to answer GETs that belong
// to a retired request set.
var meshLegRetiredCh = func() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// meshLegDispatch is one GET response batch stamped with its X-B sequence.
type meshLegDispatch struct {
	frames []frame.Frame
	seq    uint64
}

const (
	// meshLegPostGap jumps over a missing POST sequence after this long; the
	// inner TCP retransmits what was actually lost.
	meshLegPostGap = 2 * time.Second
	// meshLegPostMaxBytes caps the reorder buffer.
	meshLegPostMaxBytes = 16 << 20
	// meshLegDispatchMaxBytes caps one GET response batch.
	meshLegDispatchMaxBytes = 64 << 10
	// meshLegWantMax caps the X-N suggestion. The client clamps it to its own
	// pool anyway; this only keeps a pathological backlog from sending a silly
	// header value.
	meshLegWantMax = 256
)

func newPassiveMeshLegCarrier() *passiveMeshLegCarrier {
	c := &passiveMeshLegCarrier{
		in:          make(chan legRecvResult, 256),
		out:         make(chan frame.Frame, 256),
		closed:      make(chan struct{}),
		postNext:    1,
		postPending: make(map[uint64][]frame.Frame),
		postWake:    make(chan struct{}, 1),
		getCh:       make(chan meshLegDispatch, 16),
		getRetire:   make(chan struct{}),
	}
	go c.postDeliveryLoop()
	go c.dispatchLoop()
	return c
}

// beginGetGen binds one GET to the client's request set. A generation change
// retires every in-flight GET of the previous set and hands its channel over to
// the new set: batches already queued there are carried over, and the new base
// is the first such batch so the client neither stalls nor drops them. Returns
// the base, the set's batch channel and its retirement signal. Base 0 means the
// client sent no generation and keeps sync-to-first semantics.
func (c *passiveMeshLegCarrier) beginGetGen(gen uint64) (uint64, <-chan meshLegDispatch, <-chan struct{}) {
	c.getMu.Lock()
	defer c.getMu.Unlock()
	if gen != 0 && gen < c.getGen {
		// A GET issued by a retired request set can reach the server after its
		// successor started. Letting it switch the carrier back would retire
		// the live set's GETs and let a dead request consume a batch, so it is
		// answered "retired" instead.
		return 0, nil, meshLegRetiredCh
	}
	if gen != 0 && gen > c.getGen {
		c.getGen = gen
		old := c.getCh
		carry := make([]meshLegDispatch, 0, cap(old))
		var drained uint64
		for {
			select {
			case d := <-old:
				carry = append(carry, d)
				if d.seq > drained {
					drained = d.seq
				}
				continue
			default:
			}
			break
		}
		close(c.getRetire)
		c.getCh = make(chan meshLegDispatch, cap(old)+1)
		c.getRetire = make(chan struct{})
		c.getDrained = drained
		for _, d := range carry {
			c.getCh <- d
		}
		switch {
		case len(carry) > 0:
			c.getBase = carry[0].seq
		case c.pendingSeq != 0:
			// deliver holds a batch that has not reached a visible channel yet.
			// Anchoring here keeps the client from discarding it as stale.
			c.getBase = c.pendingSeq
		default:
			c.getBase = atomic.LoadUint64(&c.dispatchSeq) + 1
		}
		util.LogModuleInfo("p2p", "[MESH-LEG] GET generation switch: gen=%d base=%d carried=%d drained=%d pending=%d",
			gen, c.getBase, len(carry), c.getDrained, c.pendingSeq)
	}
	return c.getBase, c.getCh, c.getRetire
}

// nextBatch waits for the next batch of the given request set. ok=false means
// the carrier is closed; retired=true means a newer request set took over, so
// the caller must discard the result instead of treating it as data. A batch
// with no frames and ok=true is a poll timeout.
func (c *passiveMeshLegCarrier) nextBatch(ctx context.Context, gen uint64, wait time.Duration) (MeshLegBatch, bool, bool) {
	base, ch, retire := c.beginGetGen(gen)

	timer := time.NewTimer(wait)
	defer timer.Stop()

	// Prefer an already-cancelled request over consuming a batch: a canceled
	// response can never deliver its frames.
	select {
	case <-ctx.Done():
		return MeshLegBatch{Base: base, Want: c.wantInflight()}, true, false
	default:
	}

	select {
	case d := <-ch:
		// Count the dequeue before computing the hint: want is the work still
		// queued after this batch, plus one idle waiter.
		atomic.AddUint64(&c.dequeuedSeq, 1)
		c.getMu.Lock()
		stale := c.getGen != gen || c.getCh != ch
		c.getMu.Unlock()
		if gen != 0 && stale {
			// deliver() re-hands this batch to the newer set, so drop the
			// orphan copy read by this retired GET.
			return MeshLegBatch{Want: c.wantInflight()}, true, true
		}
		if ctx.Err() != nil {
			return MeshLegBatch{Base: base, Want: c.wantInflight()}, true, true
		}
		return MeshLegBatch{Frames: d.frames, Seq: d.seq, Base: base, Want: c.wantInflight()}, true, false
	case <-retire:
		return MeshLegBatch{Want: c.wantInflight()}, true, true
	case <-timer.C:
		return MeshLegBatch{Base: base, Want: c.wantInflight()}, true, false
	case <-ctx.Done():
		return MeshLegBatch{Base: base, Want: c.wantInflight()}, true, false
	case <-c.closed:
		return MeshLegBatch{}, false, false
	}
}

// wantInflight is the X-N suggestion: batches produced but not yet taken by a
// GET, plus one idle waiter. It is a direct Little's-law target, not a tuned
// constant: with N queued batches the client needs N+1 GETs to drain them and
// keep exactly one waiting.
func (c *passiveMeshLegCarrier) wantInflight() int {
	produced := atomic.LoadUint64(&c.dispatchSeq)
	taken := atomic.LoadUint64(&c.dequeuedSeq)
	if produced <= taken {
		return 1
	}
	want := int(produced-taken) + 1
	if want > meshLegWantMax {
		want = meshLegWantMax
	}
	return want
}

// dispatchLoop is the only reader of out. It groups contiguous frames into one
// GET batch and stamps it with the next X-B in true production order, so
// concurrent GET loops can always restore that order.
func (c *passiveMeshLegCarrier) dispatchLoop() {
	for {
		var first frame.Frame
		select {
		case first = <-c.out:
		case <-c.closed:
			return
		}
		batch := []frame.Frame{first}
		size := 3 + len(first.Payload)
		for size < meshLegDispatchMaxBytes {
			select {
			case f := <-c.out:
				batch = append(batch, f)
				size += 3 + len(f.Payload)
				continue
			default:
			}
			break
		}
		c.deliver(meshLegDispatch{frames: batch, seq: atomic.AddUint64(&c.dispatchSeq, 1)})
	}
}

// deliver hands a batch to the current request set, re-reading the target when
// a switch retires it mid-hand-off so no batch is lost or delivered twice.
func (c *passiveMeshLegCarrier) deliver(d meshLegDispatch) {
	c.getMu.Lock()
	c.pendingSeq = d.seq
	c.getMu.Unlock()
	for {
		c.getMu.Lock()
		ch, retire := c.getCh, c.getRetire
		c.getMu.Unlock()
		select {
		case ch <- d:
			c.getMu.Lock()
			switch {
			case c.getCh == ch:
				c.pendingSeq = 0
				c.getMu.Unlock()
				return
			case d.seq <= c.getDrained:
				// The switch drained this batch into the new set's channel;
				// re-handing it would duplicate it.
				c.pendingSeq = 0
				c.getMu.Unlock()
				return
			}
			c.getMu.Unlock()
			// Retired before the send completed; the copy has no live reader,
			// so retry on the new channel.
		case <-retire:
			// Switched before the send completed; retry on the new channel.
		case <-c.closed:
			c.getMu.Lock()
			if c.pendingSeq == d.seq {
				c.pendingSeq = 0
			}
			c.getMu.Unlock()
			return
		}
	}
}

// Send enqueues a frame for the peer; the GET handler drains it. Never blocks.
func (c *passiveMeshLegCarrier) Send(frameType byte, payload []byte, isControl bool) error {
	pkt := make([]byte, len(payload))
	copy(pkt, payload)
	select {
	case c.out <- frame.Frame{Type: frameType, Payload: pkt, Control: isControl}:
		return nil
	case <-c.closed:
		return io.ErrClosedPipe
	default:
		return errMeshLegQueueFull
	}
}

func (c *passiveMeshLegCarrier) SendBatch(frames []frame.Frame) error {
	for _, f := range frames {
		if err := c.Send(f.Type, f.Payload, f.Control); err != nil {
			return err
		}
	}
	return nil
}

// Recv returns frames POSTed by the peer.
func (c *passiveMeshLegCarrier) Recv() (byte, []byte, error) {
	select {
	case r := <-c.in:
		return r.frameType, r.payload, r.err
	case <-c.closed:
		return 0, nil, io.ErrClosedPipe
	}
}

// PushInbound hands one POST body frame to the session read path out of order.
func (c *passiveMeshLegCarrier) PushInbound(frameType byte, payload []byte) error {
	pkt := make([]byte, len(payload))
	copy(pkt, payload)
	return c.push(legRecvResult{frameType: frameType, payload: pkt})
}

// PushBatch hands one POST body (already parsed into frames) to the session in
// client write order. seq is the X-S write sequence; 0 means unordered. gen is
// the client's X-G request-set generation, genBase the first X-S of that set: on
// a generation change the reorder base snaps to genBase so a reopened request
// set is delivered immediately instead of waiting out the gap timeout, while
// concurrent POSTs of the new set still reorder normally.
func (c *passiveMeshLegCarrier) PushBatch(seq, gen, genBase uint64, frames []frame.Frame) error {
	c.postMu.Lock()
	if gen != 0 && gen < c.postGen {
		// A POST issued by a retired request set can arrive after its successor
		// started. Its sequences predate the new base and switching back would
		// discard the live set's buffered batches, so drop it outright.
		c.postMu.Unlock()
		return nil
	}
	if gen != 0 && gen > c.postGen {
		c.postGen = gen
		c.postPending = make(map[uint64][]frame.Frame)
		c.postBytes = 0
		c.postGapAt = time.Time{}
		switch {
		case genBase > 0:
			c.postNext = genBase
		case seq > 0:
			c.postNext = seq
		default:
			c.postNext = 1
		}
		util.LogModuleInfo("p2p", "[MESH-LEG] X-G generation switch: gen=%d base=%d", gen, c.postNext)
	}
	c.postMu.Unlock()
	if seq == 0 {
		for _, f := range frames {
			if err := c.PushInbound(f.Type, f.Payload); err != nil {
				return err
			}
		}
		return nil
	}
	chunk := make([]frame.Frame, 0, len(frames))
	for _, f := range frames {
		pkt := make([]byte, len(f.Payload))
		copy(pkt, f.Payload)
		chunk = append(chunk, frame.Frame{Type: f.Type, Payload: pkt, Control: f.Control})
	}
	c.postMu.Lock()
	if seq >= c.postNext {
		if _, dup := c.postPending[seq]; !dup {
			c.postPending[seq] = chunk
			for _, f := range chunk {
				c.postBytes += 3 + len(f.Payload)
			}
		}
	}
	c.postMu.Unlock()
	select {
	case c.postWake <- struct{}{}:
	default:
	}
	return nil
}

func (c *passiveMeshLegCarrier) push(r legRecvResult) error {
	select {
	case c.in <- r:
		return nil
	case <-c.closed:
		return io.ErrClosedPipe
	default:
		return errMeshLegQueueFull
	}
}

// postDeliveryLoop is the only consumer that moves ordered POST batches into
// in. A ticker enforces the gap timeout even when no further POST arrives.
func (c *passiveMeshLegCarrier) postDeliveryLoop() {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-c.closed:
			return
		case <-c.postWake:
		case <-ticker.C:
		}
		c.skipStalePostGap()
		for {
			c.postMu.Lock()
			batch, ok := c.postPending[c.postNext]
			if ok {
				delete(c.postPending, c.postNext)
				c.postNext++
				for _, f := range batch {
					c.postBytes -= 3 + len(f.Payload)
				}
				c.postGapAt = time.Time{}
			}
			c.postMu.Unlock()
			if !ok {
				break
			}
			for _, f := range batch {
				if err := c.push(legRecvResult{frameType: f.Type, payload: f.Payload}); err != nil {
					if err == io.ErrClosedPipe {
						return
					}
					// in is full: the session is slower than the wire. Block
					// until it drains rather than dropping the batch.
					select {
					case c.in <- legRecvResult{frameType: f.Type, payload: f.Payload}:
					case <-c.closed:
						return
					}
				}
			}
		}
	}
}

// skipStalePostGap jumps over a missing sequence after the gap timeout (or
// when the reorder buffer exceeds its byte cap).
func (c *passiveMeshLegCarrier) skipStalePostGap() {
	c.postMu.Lock()
	defer c.postMu.Unlock()
	if len(c.postPending) == 0 {
		c.postGapAt = time.Time{}
		return
	}
	now := time.Now()
	if c.postGapAt.IsZero() {
		c.postGapAt = now
		return
	}
	if now.Sub(c.postGapAt) < meshLegPostGap && c.postBytes <= meshLegPostMaxBytes {
		return
	}
	var min uint64
	first := true
	for s := range c.postPending {
		if first || s < min {
			min = s
			first = false
		}
	}
	if first || min <= c.postNext {
		return
	}
	reason := "timeout"
	if c.postBytes > meshLegPostMaxBytes {
		reason = "bytes"
	}
	// Only sequences that never arrived are skipped: every received batch is
	// >= min and is delivered in order once postNext resumes at min.
	skipped := min - c.postNext
	util.LogModuleWarn("p2p", "[MESH-LEG] post gap skip: expected=%d resume=%d skipped=%d waited=%v pending=%d bytes=%d reason=%s",
		c.postNext, min, skipped, now.Sub(c.postGapAt), len(c.postPending), c.postBytes, reason)
	c.postNext = min
	c.postGapAt = time.Time{}
}

func (c *passiveMeshLegCarrier) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}
