package p2p

import (
	"encoding/json"
	"io"
	"net"
	"sync/atomic"
	"testing"

	"phaethon/frame"
	"phaethon/mesh"
)

// closeSpyTransport records Close without needing a live carrier.
type closeSpyTransport struct {
	closed atomic.Bool
}

func (t *closeSpyTransport) Send(byte, []byte, bool) error { return nil }
func (t *closeSpyTransport) SendBatch([]frame.Frame) error { return nil }
func (t *closeSpyTransport) Recv() (byte, []byte, error)   { return 0, nil, io.EOF }
func (t *closeSpyTransport) Close() error                  { t.closed.Store(true); return nil }

func newBindingManager(t *testing.T, h MeshHandler) *P2PManager {
	t.Helper()
	return &P2PManager{
		nodeId:      "local-node",
		meshHandler: h,
		linkQuality: map[linkQualityKey]*linkStats{},
	}
}

func linkNICFor(t *testing.T, nodeID string) *mesh.LinkNIC {
	t.Helper()
	_, subnet, err := net.ParseCIDR("100.64.2.0/24")
	if err != nil {
		t.Fatalf("parse subnet: %v", err)
	}
	return mesh.NewLinkNIC(9, nil, nodeID, subnet)
}

// TestEstablishRejectsTLSCNMismatch: the first gossip's hop-0 nodeID must match
// the CN proven by the inner mTLS handshake before mesh registration.
func TestEstablishRejectsTLSCNMismatch(t *testing.T) {
	h := &recordingMeshHandler{nic: linkNICFor(t, "cert-node")}
	m := newBindingManager(t, h)
	tr := &closeSpyTransport{}
	peer := &Peer{ID: "1", transport: tr, tlsPeerCN: "cert-node", pingTracker: newPingTracker()}

	info := gossipWithSubnet("attacker-node", "100.64.2.0/24")
	info.ProtocolVersion = P2PProtocolVersion
	info.MinProtocolVersion = mesh.P2PProtocolVersionMin

	m.establishPeerFromGossip(peer, info)

	if !tr.closed.Load() {
		t.Fatal("mismatched gossip nodeID did not close the session")
	}
	if peer.NodeID != "" {
		t.Fatalf("peer.NodeID = %q, want empty after rejection", peer.NodeID)
	}
	if h.registerCalled {
		t.Fatal("mismatched peer was registered with the mesh")
	}
}

// TestEstablishAcceptsMatchingTLSCN: a matching CN/gossip nodeID establishes.
func TestEstablishAcceptsMatchingTLSCN(t *testing.T) {
	h := &recordingMeshHandler{nic: linkNICFor(t, "cert-node")}
	m := newBindingManager(t, h)
	tr := &closeSpyTransport{}
	peer := &Peer{ID: "1", transport: tr, tlsPeerCN: "cert-node", pingTracker: newPingTracker()}

	info := gossipWithSubnet("cert-node", "100.64.2.0/24")
	info.ProtocolVersion = P2PProtocolVersion
	info.MinProtocolVersion = mesh.P2PProtocolVersionMin

	m.establishPeerFromGossip(peer, info)

	if tr.closed.Load() {
		t.Fatal("matching gossip nodeID was rejected")
	}
	if peer.NodeID != "cert-node" {
		t.Fatalf("peer.NodeID = %q, want cert-node", peer.NodeID)
	}
	if !h.registerCalled {
		t.Fatal("matching peer was not registered with the mesh")
	}
}

type authorizingMeshHandler struct {
	*recordingMeshHandler
	allowed string
	called  bool
}

func (h *authorizingMeshHandler) AuthorizePeerIdentity(_, fingerprint string) bool {
	h.called = true
	return h.allowed != "" && h.allowed == fingerprint
}

func TestEstablishRequiresRosterAuthorizedFingerprint(t *testing.T) {
	h := &authorizingMeshHandler{recordingMeshHandler: &recordingMeshHandler{nic: linkNICFor(t, "cert-node")}, allowed: "good-fp"}
	m := newBindingManager(t, h)
	info := gossipWithSubnet("cert-node", "100.64.2.0/24")
	info.ProtocolVersion = P2PProtocolVersion
	info.MinProtocolVersion = mesh.P2PProtocolVersionMin

	bad := &closeSpyTransport{}
	peer := &Peer{ID: "1", transport: bad, tlsPeerCN: "cert-node", tlsPeerFingerprint: "bad-fp", pingTracker: newPingTracker()}
	m.establishPeerFromGossip(peer, info)
	if !h.called || !bad.closed.Load() || h.registerCalled {
		t.Fatalf("unrostered fingerprint called=%v closed=%v registered=%v, want called/closed/not-registered",
			h.called, bad.closed.Load(), h.registerCalled)
	}

	h.called, h.registerCalled = false, false
	good := &closeSpyTransport{}
	peer2 := &Peer{ID: "2", transport: good, tlsPeerCN: "cert-node", tlsPeerFingerprint: "good-fp", pingTracker: newPingTracker()}
	m.establishPeerFromGossip(peer2, info)
	if !h.called || good.closed.Load() || !h.registerCalled {
		t.Fatalf("rostered fingerprint called=%v closed=%v registered=%v, want called/open/registered",
			h.called, good.closed.Load(), h.registerCalled)
	}
}

// TestGossipRejectsLaterNodeIDChangeAwayFromTLS: an established session must not
// migrate to a different nodeID on the same TLS connection.
func TestGossipRejectsLaterNodeIDChangeAwayFromTLS(t *testing.T) {
	m := newBindingManager(t, nil)
	tr := &closeSpyTransport{}
	peer := &Peer{
		ID:          "1",
		transport:   tr,
		tlsPeerCN:   "cert-node",
		NodeID:      "cert-node",
		RemoteSeq:   1,
		pingTracker: newPingTracker(),
	}

	info := mesh.GossipInfo{
		ProtocolVersion:    P2PProtocolVersion,
		MinProtocolVersion: mesh.P2PProtocolVersionMin,
		Seq:                1,
		ClaimedSubnets: []mesh.GossipClaimedSubnet{
			{NodeID: "other-node", Subnet: "100.64.2.0/24", Hop: 0},
		},
	}
	payload, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	m.handleGossip(peer, payload)

	if !tr.closed.Load() {
		t.Fatal("nodeID change away from the TLS CN did not close the session")
	}
	if peer.NodeID != "cert-node" {
		t.Fatalf("peer.NodeID changed to %q despite TLS binding", peer.NodeID)
	}
}
