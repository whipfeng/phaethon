package mesh

import (
	"net"
	"testing"
)

// newUturnMesh builds a router whose best path to desk-b goes through qgw,
// reproducing the qg/qgw mutual-view loop observed in production.
func newUturnMesh() *MeshManager {
	_, subnet, _ := net.ParseCIDR("100.0.0.0/16")
	m := &MeshManager{nodeID: "qg", subnet: subnet}
	m.routeTable.Store(&routeTable{
		bestPaths: map[string]dijkstraResult{
			"qgw":    {NextHop: "qgw"},
			"desk-b": {NextHop: "qgw"},
			"jf":     {NextHop: "jf"},
		},
		subnetOwner: map[[4]byte]string{
			{100, 209, 0, 0}: "qgw",
			{100, 135, 0, 0}: "desk-b",
			{100, 2, 0, 0}:   "jf",
		},
	})
	return m
}

// A frame for a third node arriving from the neighbor our own route points at
// would be bounced straight back — a two-node loop. It must be suppressed at
// ingress (split horizon) and released exactly once.
func TestUturnGenuineLoopDropped(t *testing.T) {
	m := newUturnMesh()
	frame := fastPathFrame(net.IPv4(100, 135, 0, 10)) // owner desk-b
	released := 0

	m.handleMeshFrame("qgw", nil, frame, func() { released++ })

	if released != 1 {
		t.Fatalf("release called %d times, want 1", released)
	}
	if got := m.uturnDropCount; got != 1 {
		t.Fatalf("uturnDropCount = %d, want 1", got)
	}
	if got := m.uturnCount; got != 1 {
		t.Fatalf("uturnCount = %d, want 1", got)
	}
}

// A frame addressed into the sender's own subnet (owner == sender) is normal
// delivery, not a loop: it must not be suppressed.
func TestUturnOwnerSenderNotDropped(t *testing.T) {
	m := newUturnMesh()
	sender := &fakePeerSender{}
	nic := NewLinkNIC(9, sender, "jf", nil)
	disp := &recordingDispatcher{}
	nic.Attach(disp)

	frame := fastPathFrame(net.IPv4(100, 2, 0, 10)) // owner jf == sender
	released := 0
	m.handleMeshFrame("jf", nic, frame, func() { released++ })

	if got := m.uturnDropCount; got != 0 {
		t.Fatalf("uturnDropCount = %d, want 0 (owner traffic must not be dropped)", got)
	}
	if got := m.uturnCount; got != 1 {
		t.Fatalf("uturnCount = %d, want 1", got)
	}
	if len(disp.pkts) != 1 {
		t.Fatalf("injected %d packets into netstack, want 1", len(disp.pkts))
	}
}
