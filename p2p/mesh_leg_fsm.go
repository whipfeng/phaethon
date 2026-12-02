package p2p

import "time"

// MESH data leg per-link state machine — active (dialer) side only
// (docs/plans/htunnel-p2p-control-data-planes.md §3.3).
//
// There is no channel-establishment step and no passive-side state. A BIND
// base advertises mesh:true as a static property and serves any request whose
// X-L matches its own link Seq; the active side only decides when to start the
// X-L POST/GET request set:
//
//	none ──peer mesh:true + RemoteSeq──► active ──failure/K──► backoff
//	  ▲                                      │                   │
//	  └──────────────── R ────────────────────────────────────────┘
//
// UDP takes precedence: while the UDP leg is active the MESH leg is closed and
// data stays on BIND; it re-opens only after UDP falls back.
type meshLegPhase int

const (
	meshLegNone meshLegPhase = iota
	meshLegActive
	meshLegBackoff
)

func (p meshLegPhase) String() string {
	switch p {
	case meshLegNone:
		return "none"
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

type meshLegFSM struct {
	enabled bool // dialer base can carry the X-L request set
	timings udpLegTimings

	phase meshLegPhase

	peerMesh  bool   // peer advertised mesh:true
	remoteSeq uint16 // peer's link Seq; zero means not addressable yet
	udpActive bool   // UDP leg is active → MESH suppressed

	refluxDeadline time.Time
	backoffUntil   time.Time
}

func newMeshLegFSM(enabled bool, timings udpLegTimings) *meshLegFSM {
	if timings.refluxTimeout <= 0 {
		timings.refluxTimeout = defaultUDPLegTimings.refluxTimeout
	}
	if timings.backoff <= 0 {
		timings.backoff = defaultUDPLegTimings.backoff
	}
	return &meshLegFSM{enabled: enabled, timings: timings, phase: meshLegNone}
}

func (f *meshLegFSM) Phase() meshLegPhase { return f.phase }

// RouteDataViaMesh: data frames should use the MESH leg. Requires an address
// and no active UDP leg.
func (f *meshLegFSM) RouteDataViaMesh() bool {
	return f.phase == meshLegActive && !f.udpActive && f.remoteSeq != 0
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
		wasActive := f.phase == meshLegActive
		f.phase = meshLegNone
		f.refluxDeadline = time.Time{}
		f.backoffUntil = time.Time{}
		if wasActive {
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
		if f.phase == meshLegActive {
			return f.fallback(now)
		}
		return nil
	}
	if f.phase == meshLegActive {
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
	if udpActive && f.phase == meshLegActive {
		f.phase = meshLegNone
		f.refluxDeadline = time.Time{}
		return []meshLegAction{meshActClose}
	}
	if !udpActive && (f.phase == meshLegNone || f.phase == meshLegBackoff) {
		return f.tryActivate(now)
	}
	return nil
}

// OnRequestResult: feedback from the X-L request set.
func (f *meshLegFSM) OnRequestResult(now time.Time, ok bool) []meshLegAction {
	if f.phase != meshLegActive {
		return nil
	}
	if !ok {
		return f.fallback(now)
	}
	f.refluxDeadline = now.Add(f.timings.refluxTimeout)
	return nil
}

// Tick drives K (reflux timeout), R (backoff expiry) and self-healing.
func (f *meshLegFSM) Tick(now time.Time) []meshLegAction {
	switch f.phase {
	case meshLegActive:
		if !f.refluxDeadline.IsZero() && !now.Before(f.refluxDeadline) {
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

// tryActivate opens the leg when every condition holds.
func (f *meshLegFSM) tryActivate(now time.Time) []meshLegAction {
	if !f.enabled || !f.peerMesh || f.remoteSeq == 0 || f.udpActive {
		return nil
	}
	if f.phase == meshLegActive {
		return nil
	}
	f.phase = meshLegActive
	f.refluxDeadline = now.Add(f.timings.refluxTimeout)
	return []meshLegAction{meshActOpen}
}

func (f *meshLegFSM) fallback(now time.Time) []meshLegAction {
	f.phase = meshLegBackoff
	f.refluxDeadline = time.Time{}
	f.backoffUntil = now.Add(f.timings.backoff)
	return []meshLegAction{meshActClose}
}
