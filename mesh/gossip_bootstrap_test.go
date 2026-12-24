package mesh

import (
	"testing"

	"phaethon/identity"
)

// TestBuildGossipBootstrapOmitsPeerLSAs locks the Phase 2 contract: the
// adjacency bootstrap carries only our own LSA plus the full digest vector;
// other nodes' real LSA content must be pulled via FrameGossipPull.
func TestBuildGossipBootstrapOmitsPeerLSAs(t *testing.T) {
	prev := identity.Current()
	identity.SetCurrent(nil)
	t.Cleanup(func() { identity.SetCurrent(prev) })

	topo := NewTopology("self")
	topo.lsaTable[lsaKey{typ: LSATypeTopology, origin: "peer"}] = &NodeLSA{
		Type:    LSATypeTopology,
		Origin:  "peer",
		Subnet:  "203.0.113.0/24",
		Version: 1,
	}
	m := &MeshManager{nodeID: "self", subnetStr: "198.51.100.0/24", topology: topo}

	boot := m.BuildGossipBootstrap()
	if len(boot.ClaimedSubnets) != 1 {
		t.Fatalf("bootstrap claims = %d, want only own LSA", len(boot.ClaimedSubnets))
	}
	if boot.ClaimedSubnets[0].NodeID != "self" {
		t.Fatalf("bootstrap claim = %q, want self", boot.ClaimedSubnets[0].NodeID)
	}

	var haveSelf, havePeer bool
	for _, d := range boot.Digests {
		if d.Type != LSATypeTopology {
			continue
		}
		switch d.Origin {
		case "self":
			haveSelf = true
		case "peer":
			havePeer = true
		}
	}
	if !haveSelf || !havePeer {
		t.Fatalf("digests self=%v peer=%v, want both", haveSelf, havePeer)
	}

	full := m.BuildGossipInfo()
	var fullHasPeer bool
	for _, c := range full.ClaimedSubnets {
		if c.NodeID == "peer" {
			fullHasPeer = true
		}
	}
	if !fullHasPeer {
		t.Fatal("full bootstrap lost the peer LSA (legacy path broken)")
	}
}
