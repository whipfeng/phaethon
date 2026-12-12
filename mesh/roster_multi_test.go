package mesh

import "testing"

// TestPeerAuthorizedAcceptsMultipleFingerprints：换证灰度期同一 nodeID 的
// 旧/新指纹必须同时被 roster 授权，名单外的指纹仍然拒绝。
func TestPeerAuthorizedAcceptsMultipleFingerprints(t *testing.T) {
	rosterTestDB(t)
	topo := &Topology{identityRequired: true}
	topo.lsaTable = make(map[lsaKey]*NodeLSA)
	topo.lsaTable[lsaKey{typ: LSATypeRoster, origin: RosterOrigin}] = &NodeLSA{
		Type:   LSATypeRoster,
		Origin: RosterOrigin,
		Roster: &RosterLSA{Epoch: 2, Entries: []RosterEntry{
			{NodeID: "nodeX", Fingerprint: "old-fp"},
			{NodeID: "nodeX", Fingerprint: "new-fp"},
		}},
	}

	if !topo.PeerAuthorized("nodeX", "old-fp") {
		t.Fatal("retiring fingerprint must stay authorized")
	}
	if !topo.PeerAuthorized("nodeX", "new-fp") {
		t.Fatal("active fingerprint must be authorized")
	}
	if topo.PeerAuthorized("nodeX", "other-fp") {
		t.Fatal("fingerprint absent from the roster must be rejected")
	}
	if topo.PeerAuthorized("nodeY", "new-fp") {
		t.Fatal("node absent from the roster must be rejected")
	}
}
