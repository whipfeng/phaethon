package p2p

import (
	"testing"
	"time"
)

func meshTestTimings() udpLegTimings {
	return udpLegTimings{refluxTimeout: 10 * time.Second, backoff: 60 * time.Second}
}

func hasMeshAction(acts []meshLegAction, want meshLegAction) bool {
	for _, a := range acts {
		if a == want {
			return true
		}
	}
	return false
}

func newMeshTestFSM(enabled bool) *meshLegFSM {
	return newMeshLegFSM(enabled, meshTestTimings())
}

func TestMeshFSMRequiresMeshBitAndSeq(t *testing.T) {
	now := time.Unix(1000, 0)
	f := newMeshTestFSM(true)

	if acts := f.OnPeerGossip(now, true, 0); len(acts) != 0 || f.Phase() != meshLegNone {
		t.Fatalf("no RemoteSeq: phase=%v acts=%v, want none/none", f.Phase(), acts)
	}
	if acts := f.OnPeerGossip(now, false, 7); len(acts) != 0 || f.Phase() != meshLegNone {
		t.Fatalf("no mesh bit: phase=%v acts=%v, want none/none", f.Phase(), acts)
	}

	acts := f.OnPeerGossip(now, true, 7)
	if f.Phase() != meshLegActive {
		t.Fatalf("phase = %v, want active", f.Phase())
	}
	if !hasMeshAction(acts, meshActOpen) {
		t.Fatalf("actions = %v, want Open", acts)
	}
	if !f.RouteDataViaMesh() {
		t.Fatal("active leg should route data via MESH")
	}
}

func TestMeshFSMPeerWithdraws(t *testing.T) {
	now := time.Unix(1000, 0)
	f := newMeshTestFSM(true)
	f.OnPeerGossip(now, true, 7)

	acts := f.OnPeerGossip(now.Add(time.Second), false, 7)
	if f.Phase() != meshLegBackoff {
		t.Fatalf("phase = %v, want backoff", f.Phase())
	}
	if !hasMeshAction(acts, meshActClose) {
		t.Fatalf("actions = %v, want Close", acts)
	}
	if f.RouteDataViaMesh() {
		t.Fatal("backoff leg must not carry data")
	}
}

func TestMeshFSMRequestFailureBackoffAndRetry(t *testing.T) {
	now := time.Unix(1000, 0)
	f := newMeshTestFSM(true)
	f.OnPeerGossip(now, true, 7)

	acts := f.OnRequestResult(now, false)
	if f.Phase() != meshLegBackoff || !hasMeshAction(acts, meshActClose) {
		t.Fatalf("failure: phase=%v acts=%v, want backoff/Close", f.Phase(), acts)
	}
	if acts := f.Tick(now.Add(30 * time.Second)); len(acts) != 0 {
		t.Fatalf("before R: acts=%v, want none", acts)
	}
	acts = f.Tick(now.Add(61 * time.Second))
	if f.Phase() != meshLegActive || !hasMeshAction(acts, meshActOpen) {
		t.Fatalf("after R: phase=%v acts=%v, want active/Open", f.Phase(), acts)
	}
}

func TestMeshFSMRefluxTimeout(t *testing.T) {
	now := time.Unix(1000, 0)
	f := newMeshTestFSM(true)
	f.OnPeerGossip(now, true, 7)

	// A successful request extends the deadline; otherwise K elapses.
	f.OnRequestResult(now.Add(5*time.Second), true)
	if acts := f.Tick(now.Add(10 * time.Second)); len(acts) != 0 {
		t.Fatalf("within K: acts=%v, want none", acts)
	}
	acts := f.Tick(now.Add(16 * time.Second))
	if f.Phase() != meshLegBackoff || !hasMeshAction(acts, meshActClose) {
		t.Fatalf("K expiry: phase=%v acts=%v, want backoff/Close", f.Phase(), acts)
	}
}

func TestMeshFSMUDPActiveSuppressesAndRestores(t *testing.T) {
	now := time.Unix(1000, 0)
	f := newMeshTestFSM(true)
	f.OnPeerGossip(now, true, 7)

	acts := f.OnUDPActive(now, true)
	if f.Phase() != meshLegNone {
		t.Fatalf("phase = %v, want none while UDP active", f.Phase())
	}
	if !hasMeshAction(acts, meshActClose) {
		t.Fatalf("actions = %v, want Close", acts)
	}
	if f.RouteDataViaMesh() {
		t.Fatal("UDP active must suppress the MESH leg")
	}
	// Tick/gossip must not re-open while UDP is active.
	if acts := f.Tick(now.Add(time.Minute)); len(acts) != 0 {
		t.Fatalf("UDP active tick: acts=%v, want none", acts)
	}
	if acts := f.OnPeerGossip(now.Add(time.Minute), true, 7); len(acts) != 0 {
		t.Fatalf("UDP active gossip: acts=%v, want none", acts)
	}

	acts = f.OnUDPActive(now.Add(2*time.Minute), false)
	if f.Phase() != meshLegActive || !hasMeshAction(acts, meshActOpen) {
		t.Fatalf("UDP gone: phase=%v acts=%v, want active/Open", f.Phase(), acts)
	}
}

func TestMeshFSMDisableWhileActiveCloses(t *testing.T) {
	now := time.Unix(1000, 0)
	f := newMeshTestFSM(true)
	f.OnPeerGossip(now, true, 7)

	acts := f.SetEnabled(now, false)
	if f.Phase() != meshLegNone {
		t.Fatalf("phase = %v, want none", f.Phase())
	}
	if !hasMeshAction(acts, meshActClose) {
		t.Fatalf("actions = %v, want Close", acts)
	}
	if acts := f.Tick(now.Add(time.Hour)); len(acts) != 0 {
		t.Fatalf("disabled tick: acts=%v, want none", acts)
	}
}

func TestMeshFSMRoutesOnlyWhenActive(t *testing.T) {
	now := time.Unix(1000, 0)
	f := newMeshTestFSM(true)
	if f.RouteDataViaMesh() {
		t.Fatal("fresh leg must not route data")
	}
	// Repeated gossip while active is a no-op, not a second Open.
	f.OnPeerGossip(now, true, 7)
	if acts := f.OnPeerGossip(now.Add(time.Second), true, 7); len(acts) != 0 {
		t.Fatalf("already active gossip: acts=%v, want none", acts)
	}
}
