package mesh

import "testing"

// linkTestSender is a PeerSender whose link identity is configurable, so a test
// can model several links to the same node (different proxies) and a reconnect
// of one of them (same proxy, new seq).
type linkTestSender struct {
	nodeID    string
	proxy     string
	localSeq  uint16
	remoteQ   uint16
	legMTU    uint16
	confirmed uint16
	linkNIC   *LinkNIC
}

func (s *linkTestSender) Send([]byte) error         { return nil }
func (s *linkTestSender) SendGossip([]byte)         {}
func (s *linkTestSender) GossipFields() (bool, int) { return false, 0 }
func (s *linkTestSender) LaneAckFields() (bool, bool, bool, []GossipLaneRx, int) {
	return false, false, false, nil, 0
}

// MeshCapable mirrors the per-link gossip contract; tests do not use the MESH leg.
func (s *linkTestSender) MeshCapable() bool          { return false }
func (s *linkTestSender) GetNodeID() string          { return s.nodeID }
func (s *linkTestSender) GetProxyName() string       { return s.proxy }
func (s *linkTestSender) SendGossipPull(data []byte) {}
func (s *linkTestSender) SendLinkSignal(data []byte) {}

func (s *linkTestSender) SupportsIdentity() bool   { return false }
func (s *linkTestSender) GetLocalSeq() uint16      { return s.localSeq }
func (s *linkTestSender) GetRemoteSeq() uint16     { return s.remoteQ }
func (s *linkTestSender) GetFriendlyName() string  { return s.proxy }
func (s *linkTestSender) HasProxy() bool           { return s.proxy != "" }
func (s *linkTestSender) GetLegMTU() uint16        { return s.legMTU }
func (s *linkTestSender) GetConfirmedPMTU() uint16 { return s.confirmed }
func (s *linkTestSender) GetLinkNIC() *LinkNIC     { return s.linkNIC }

// TestRegisterPeerKeepsMultipleLinksToSameNode reproduces the desk-a case: two
// configured proxies to the same peer (desk-proxy and desk-proxy_WS) must both stay
// registered, otherwise the topology edge collapses to a single link.
func TestRegisterPeerKeepsMultipleLinksToSameNode(t *testing.T) {
	topo := NewTopology("self")
	a := &linkTestSender{nodeID: "jf", proxy: "desk-proxy", localSeq: 11, remoteQ: 21}
	b := &linkTestSender{nodeID: "jf", proxy: "desk-proxy_WS", localSeq: 12, remoteQ: 22}

	topo.RegisterPeer(a)
	topo.RegisterPeer(b)

	if got := len(topo.GetAllPeers()); got != 2 {
		t.Fatalf("peers after two links to the same node = %d, want 2", got)
	}
}

// TestRegisterPeerReplacesReconnectedLink: re-registering the same proxy with a
// new seq is a reconnect of one link, not a second link.
func TestRegisterPeerReplacesReconnectedLink(t *testing.T) {
	topo := NewTopology("self")
	old := &linkTestSender{nodeID: "jf", proxy: "desk-proxy", localSeq: 11, remoteQ: 21}
	other := &linkTestSender{nodeID: "jf", proxy: "desk-proxy_WS", localSeq: 12, remoteQ: 22}
	recon := &linkTestSender{nodeID: "jf", proxy: "desk-proxy", localSeq: 31, remoteQ: 41}

	topo.RegisterPeer(old)
	topo.RegisterPeer(other)
	topo.RegisterPeer(recon)

	peers := topo.GetAllPeers()
	if len(peers) != 2 {
		t.Fatalf("peers after reconnect = %d, want 2", len(peers))
	}
	var haveOld, haveRecon, haveOther bool
	for _, p := range peers {
		switch p.Sender {
		case old:
			haveOld = true
		case recon:
			haveRecon = true
		case other:
			haveOther = true
		}
	}
	if haveOld {
		t.Fatalf("stale entry of the reconnected link was kept")
	}
	if !haveRecon || !haveOther {
		t.Fatalf("live links missing after reconnect: recon=%v other=%v", haveRecon, haveOther)
	}
}

// TestRegisterPeerKeepsDistinctInboundLinks: links without a proxy name are
// identified by their seq pair, so two inbound links from the same node stay.
func TestRegisterPeerKeepsDistinctInboundLinks(t *testing.T) {
	topo := NewTopology("self")
	a := &linkTestSender{nodeID: "desk-a", localSeq: 5, remoteQ: 7}
	b := &linkTestSender{nodeID: "desk-a", localSeq: 6, remoteQ: 8}

	topo.RegisterPeer(a)
	topo.RegisterPeer(b)

	if got := len(topo.GetAllPeers()); got != 2 {
		t.Fatalf("peers after two inbound links = %d, want 2", got)
	}
}

// TestRegisterPeerKeepsDifferentNodes guards against over-eager dedupe.
func TestRegisterPeerKeepsDifferentNodes(t *testing.T) {
	topo := NewTopology("self")
	topo.RegisterPeer(&linkTestSender{nodeID: "jf", proxy: "desk-proxy", localSeq: 1, remoteQ: 2})
	topo.RegisterPeer(&linkTestSender{nodeID: "gg", proxy: "desk-proxy", localSeq: 1, remoteQ: 2})

	if got := len(topo.GetAllPeers()); got != 2 {
		t.Fatalf("peers for two nodes = %d, want 2", got)
	}
}

func TestRegisterPeerDoesNotCapLinksToSameNode(t *testing.T) {
	topo := NewTopology("self")
	for i := 0; i < 12; i++ {
		topo.RegisterPeer(&linkTestSender{
			nodeID: "jf", proxy: string(rune('A' + i)), localSeq: uint16(i + 1),
		})
	}
	if got := len(topo.GetAllPeers()); got != 12 {
		t.Fatalf("peers for 12 distinct links = %d, want 12", got)
	}
}
