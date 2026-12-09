package e2e

import "testing"

func TestStoreLatestAndRemove(t *testing.T) {
	s := NewStore()
	a := &Session{PeerNodeID: "nodeA", SessionIndex: 1}
	b := &Session{PeerNodeID: "nodeA", SessionIndex: 2}
	c := &Session{PeerNodeID: "nodeB", SessionIndex: 3}
	s.Put(a)
	s.Put(b)
	s.Put(c)

	if got, ok := s.Lookup("nodeA", 1); !ok || got != a {
		t.Fatal("lookup nodeA/1 failed")
	}
	if got, ok := s.Latest("nodeA"); !ok || got != b {
		t.Fatal("latest nodeA should be the most recent")
	}
	s.Remove("nodeA", 2)
	if _, ok := s.Latest("nodeA"); ok {
		t.Fatal("latest should be cleared when it was removed")
	}
	if got, ok := s.Latest("nodeA"); ok && got == b {
		t.Fatal("removed session still returned")
	}
	if _, ok := s.Lookup("nodeA", 1); !ok {
		t.Fatal("older session should remain")
	}
	if _, ok := s.Latest("nodeB"); !ok {
		t.Fatal("nodeB latest missing")
	}
}
