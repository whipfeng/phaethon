package e2e

import (
	"testing"
	"time"
)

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
	if got, ok := s.Latest("nodeA"); !ok || got != a {
		t.Fatal("latest should fall back to the remaining session")
	}
	s.Remove("nodeA", 1)
	if _, ok := s.Latest("nodeA"); ok {
		t.Fatal("latest should be cleared when no session remains")
	}
	if _, ok := s.Lookup("nodeA", 1); ok {
		t.Fatal("removed session still returned")
	}
	if _, ok := s.Latest("nodeB"); !ok {
		t.Fatal("nodeB latest missing")
	}
}

func TestStoreDrop(t *testing.T) {
	s := NewStore()
	s.Put(&Session{PeerNodeID: "nodeA", SessionIndex: 1})
	s.Put(&Session{PeerNodeID: "nodeA", SessionIndex: 2})
	s.Put(&Session{PeerNodeID: "nodeB", SessionIndex: 3})

	s.Drop("nodeA")
	if _, ok := s.Lookup("nodeA", 1); ok {
		t.Fatal("dropped session 1 still returned")
	}
	if _, ok := s.Lookup("nodeA", 2); ok {
		t.Fatal("dropped session 2 still returned")
	}
	if _, ok := s.Latest("nodeA"); ok {
		t.Fatal("dropped latest still returned")
	}
	if _, ok := s.Latest("nodeB"); !ok {
		t.Fatal("other peer session dropped")
	}
	if s.Len() != 1 {
		t.Fatalf("store len=%d want 1", s.Len())
	}
}

func TestStoreSweep(t *testing.T) {
	s := NewStore()
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }

	a := &Session{PeerNodeID: "nodeA", SessionIndex: 1}
	b := &Session{PeerNodeID: "nodeA", SessionIndex: 2}
	s.Put(a)
	now = now.Add(90 * time.Second)
	s.Put(b)

	now = now.Add(30 * time.Second) // a is 120s old, b is 30s old
	s.Sweep(time.Minute)
	if _, ok := s.Lookup("nodeA", 1); ok {
		t.Fatal("expired session kept")
	}
	if got, ok := s.Latest("nodeA"); !ok || got != b {
		t.Fatal("latest did not fall back to the fresh session")
	}

	now = now.Add(2 * time.Minute)
	s.Sweep(time.Minute)
	if _, ok := s.Latest("nodeA"); ok {
		t.Fatal("expired latest kept")
	}
	if s.Len() != 0 {
		t.Fatalf("store len=%d want 0", s.Len())
	}
}
