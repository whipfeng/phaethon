package mesh

import "testing"

// The LSA must carry the effective leg budget (declared + DPLPMTUD-confirmed),
// not just the operator declaration. Otherwise a third-party ingress computes
// pathMTU=0 (global 1400) for a multi-hop path whose far leg confirmed 1500.
func TestBuildOwnLSALegMTUUsesEffective(t *testing.T) {
	m := g1Manager(t)
	s := &linkTestSender{
		nodeID: "peer", proxy: "peer-link", localSeq: 1, remoteQ: 2,
		legMTU: 0, confirmed: 1500,
	}
	s.linkNIC = &LinkNIC{sender: s}

	own := m.buildOwnLSA([]*PeerInfo{{Sender: s}}, nil, nil)
	if len(own.Neighbors) != 1 || len(own.Neighbors[0].Links) != 1 {
		t.Fatalf("neighbors = %+v, want one link", own.Neighbors)
	}
	if got := own.Neighbors[0].Links[0].LegMTU; got != 1500 {
		t.Fatalf("LSA LegMTU = %d, want effective 1500 (declared 0, confirmed 1500)", got)
	}
}
