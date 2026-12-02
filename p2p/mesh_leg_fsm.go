package p2p

import "time"

// MESH data leg per-link state machine — active (dialer) side only
// (docs/plans/htunnel-p2p-control-data-planes.md §3.3, v2.5).
//
// The leg is probed out of band: a session ping routed over the MESH leg is
// answered by a pong that always travels the BIND control plane. A matching
// pong therefore proves the leg delivered the probe, and — because it rides
// BIND — losing it can never be the only liveness signal for the session.
//
//	none ──peer mesh:true + RemoteSeq──► probing ──matching pong──► active
//	  ▲                                     │                          │
//	  │                                     └──K no pong──► backoff ◄──┘
//	  └──────────────── R ──────────────────────────────────┘
//
// probing: pings ride the leg, data stays on BIND (an unproven leg must not
// swallow data). active: pings and data ride the leg. K without a matching
// pong retracts the whole leg to BIND and retries after R; the session itself
// is closed only by the ordinary P2P liveness path when BIND stops answering
// too.
//
// UDP takes precedence: while the UDP leg is active the MESH leg is closed and
// data stays on BIND; it re-opens only after UDP falls back.
type meshLegPhase int

const (
	meshLegNone meshLegPhase = iota
	meshLegProbing
	meshLegActive
	meshLegBackoff
)

func (p meshLegPhase) String() string {
	switch p {
	case meshLegNone:
		return "none"
	case meshLegProbing:
		return "probing"
	case meshLegActive:
		return "active"
	case meshLegBackoff:
		return "backoff"
	}
	return "unknown"
}

// meshLegAction is a side effect the transport must perform.
type meshLegAction int

const (
	meshActNone meshLegAction = iota
	meshActOpen               // start the X-L POST/GET request set
	meshActClose              // stop requests, drop back to BIND
)

// defaultMeshLegTimings: refluxTimeout is the probe window K. It must stay
// well below the P2P liveness deadline (pingTimeout 5s + 10 consecutive
// losses, so the earliest teardown is ~14s) — the leg has to retract to BIND
// before the session can be declared dead. Reused via udpLegTimings so both
// legs share the same timing vocabulary.
var defaultMeshLegTimings = udpLegTimings{
	refluxTimeout: 4 * time.Second,
	backoff:       60 * time.Second,
}

type meshLegFSM struct {
	enabled bool // dialer base can carry the X-L request set
	timings udpLegTimings

	phase meshLegPhase

	peerMesh  bool   // peer advertised mesh:true
	remoteSeq uint16 // peer's link Seq; zero means not addressable yet
	udpActive bool   // UDP leg is active → MESH suppressed

	probeDeadline  time.Time // K: no matching pong by then → backoff
	backoffUntil   time.Time
}

func newMeshLegFSM(enabled bool, timings udpLegTimings) *meshLegFSM {
	if timings.refluxTimeout <= 0 {
		timings.refluxTimeout = defaultMeshLegTimings.refluxTimeout
	}
	if timings.backoff <= 0 {
		timings.backoff = defaultMeshLegTimings.backoff
	}
	return &meshLegFSM{enabled: enabled, timings: timings, phase: meshLegNone}
}

func (f *meshLegFSM) Phase() meshLegPhase { return f.phase }

// RouteDataViaMesh: data frames should use the MESH leg. Only a confirmed
// (active) leg may carry data.
func (f *meshLegFSM) RouteDataViaMesh() bool {
	return f.phase == meshLegActive && !f.udpActive && f.remoteSeq != 0
}

// RouteProbeViaMesh: session pings should use the MESH leg. Probing needs them
// to obtain the out-of-band pong; active keeps them on the leg so a later
// silent failure is caught by the same K window.
func (f *meshLegFSM) RouteProbeViaMesh() bool {
	if f.udpActive || f.remoteSeq == 0 {
		return false
	}
	return f.phase == meshLegProbing || f.phase == meshLegActive
}

func (f *meshLegFSM) Addressable() bool { return f.remoteSeq != 0 }

// RemoteSeq returns the peer's link Seq learned from gossip.
func (f *meshLegFSM) RemoteSeq() uint16 { return f.remoteSeq }

func (f *meshLegFSM) SetEnabled(now time.Time, enabled bool) []meshLegAction {
	if f.enabled == enabled {
		return nil
	}
	f.enabled = enabled
	if !enabled {
		wasOpen := f.phase == meshLegProbing || f.phase == meshLegActive
		f.phase = meshLegNone
		f.probeDeadline = time.Time{}
		f.backoffUntil = time.Time{}
		if wasOpen {
			return []meshLegAction{meshActClose}
		}
		return nil
	}
	return f.tryActivate(now)
}

// OnPeerGossip feeds the peer's mesh bit and link Seq.
func (f *meshLegFSM) OnPeerGossip(now time.Time, peerMesh bool, remoteSeq uint16) []meshLegAction {
	f.peerMesh = peerMesh
	if remoteSeq != 0 {
		f.remoteSeq = remoteSeq
	}
	if !f.enabled || !f.peerMesh || f.remoteSeq == 0 || f.udpActive {
		if f.phase == meshLegProbing || f.phase == meshLegActive {
			return f.fallback(now)
		}
		return nil
	}
	if f.phase == meshLegProbing || f.phase == meshLegActive {
		return nil
	}
	return f.tryActivate(now)
}

// OnUDPActive suppresses MESH while the UDP leg carries data. Re-enabling goes
// through the normal Tick/activation path.
func (f *meshLegFSM) OnUDPActive(now time.Time, udpActive bool) []meshLegAction {
	if f.udpActive == udpActive {
		return nil
	}
	f.udpActive = udpActive
	if udpActive && (f.phase == meshLegProbing || f.phase == meshLegActive) {
		f.phase = meshLegNone
		f.probeDeadline = time.Time{}
		return []meshLegAction{meshActClose}
	}
	if !udpActive && (f.phase == meshLegNone || f.phase == meshLegBackoff) {
		return f.tryActivate(now)
	}
	return nil
}

// OnProbeAck: a pong matching a ping routed over the leg came back over the
// BIND control plane. Probing → active; active → refresh K.
func (f *meshLegFSM) OnProbeAck(now time.Time) []meshLegAction {
	switch f.phase {
	case meshLegProbing:
		f.phase = meshLegActive
		f.probeDeadline = now.Add(f.timings.refluxTimeout)
	case meshLegActive:
		f.probeDeadline = now.Add(f.timings.refluxTimeout)
	}
	return nil
}

// OnRequestResult: feedback from the X-L request set. Only a hard failure
// retracts the leg; success is NOT health evidence (a write accepted by a
// black-holed leg must not extend K — only a matching pong may).
func (f *meshLegFSM) OnRequestResult(now time.Time, ok bool) []meshLegAction {
	if ok {
		return nil
	}
	if f.phase == meshLegProbing || f.phase == meshLegActive {
		return f.fallback(now)
	}
	return nil
}

// Tick drives K (probe window), R (backoff expiry) and self-healing.
func (f *meshLegFSM) Tick(now time.Time) []meshLegAction {
	switch f.phase {
	case meshLegProbing, meshLegActive:
		if !f.probeDeadline.IsZero() && !now.Before(f.probeDeadline) {
			return f.fallback(now)
		}
	case meshLegBackoff:
		if now.Before(f.backoffUntil) {
			return nil
		}
		if !f.enabled {
			f.phase = meshLegNone
			return nil
		}
		return f.tryActivate(now)
	case meshLegNone:
		return f.tryActivate(now)
	}
	return nil
}

// tryActivate opens the leg when every condition holds. The leg starts in
// probing: pings ride it, data stays on BIND until a matching pong lands.
func (f *meshLegFSM) tryActivate(now time.Time) []meshLegAction {
	if !f.enabled || !f.peerMesh || f.remoteSeq == 0 || f.udpActive {
		return nil
	}
	if f.phase == meshLegProbing || f.phase == meshLegActive {
		return nil
	}
	f.phase = meshLegProbing
	f.probeDeadline = now.Add(f.timings.refluxTimeout)
	return []meshLegAction{meshActOpen}
}

func (f *meshLegFSM) fallback(now time.Time) []meshLegAction {
	f.phase = meshLegBackoff
	f.probeDeadline = time.Time{}
	f.backoffUntil = now.Add(f.timings.backoff)
	return []meshLegAction{meshActClose}
}
