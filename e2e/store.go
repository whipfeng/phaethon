package e2e

import (
	"sync"
	"time"
)

type sessionKey struct {
	NodeID string
	Index  uint32
}

type storeEntry struct {
	sess     *Session
	lastUsed time.Time
}

// Store keeps sessions accepted on the E2E control listener so the data plane
// can open packets by (ingress node, session index). Sessions are aged out so a
// long-running node does not accumulate dead indexes.
type Store struct {
	mu       sync.Mutex
	sessions map[sessionKey]storeEntry
	latest   map[string]storeEntry
	now      func() time.Time
}

func NewStore() *Store {
	return &Store{
		sessions: make(map[sessionKey]storeEntry),
		latest:   make(map[string]storeEntry),
		now:      time.Now,
	}
}

func (s *Store) Put(sess *Session) {
	if sess == nil || sess.PeerNodeID == "" {
		return
	}
	e := storeEntry{sess: sess, lastUsed: s.now()}
	s.mu.Lock()
	s.sessions[sessionKey{NodeID: sess.PeerNodeID, Index: sess.SessionIndex}] = e
	s.latest[sess.PeerNodeID] = e
	s.mu.Unlock()
}

func (s *Store) Lookup(nodeID string, index uint32) (*Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sessionKey{NodeID: nodeID, Index: index}
	e, ok := s.sessions[key]
	if !ok {
		return nil, false
	}
	e.lastUsed = s.now()
	s.sessions[key] = e
	if cur, ok := s.latest[nodeID]; ok && cur.sess == e.sess {
		s.latest[nodeID] = e
	}
	return e.sess, true
}

// Latest returns the most recent accepted session for a peer, used to seal
// return traffic without a second handshake.
func (s *Store) Latest(nodeID string) (*Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.latest[nodeID]
	if !ok {
		return nil, false
	}
	e.lastUsed = s.now()
	s.latest[nodeID] = e
	s.sessions[sessionKey{NodeID: nodeID, Index: e.sess.SessionIndex}] = e
	return e.sess, true
}

func (s *Store) Remove(nodeID string, index uint32) {
	s.mu.Lock()
	key := sessionKey{NodeID: nodeID, Index: index}
	delete(s.sessions, key)
	if cur, ok := s.latest[nodeID]; ok && cur.sess.SessionIndex == index {
		s.recomputeLatestLocked(nodeID)
	}
	s.mu.Unlock()
}

// Drop discards every accepted session for a peer. Used when the peer reports
// an unknown session index: its process restarted and lost the matching
// sessions, so all cached indexes for it are dead.
func (s *Store) Drop(nodeID string) {
	s.mu.Lock()
	for key := range s.sessions {
		if key.NodeID == nodeID {
			delete(s.sessions, key)
		}
	}
	delete(s.latest, nodeID)
	s.mu.Unlock()
}

// Sweep drops sessions idle for longer than ttl. ttl <= 0 disables expiry.
func (s *Store) Sweep(ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	affected := make(map[string]bool)
	for key, e := range s.sessions {
		if now.Sub(e.lastUsed) > ttl {
			delete(s.sessions, key)
			affected[key.NodeID] = true
		}
	}
	for nodeID := range affected {
		cur, ok := s.latest[nodeID]
		if !ok {
			continue
		}
		if _, exists := s.sessions[sessionKey{NodeID: nodeID, Index: cur.sess.SessionIndex}]; !exists {
			s.recomputeLatestLocked(nodeID)
		}
	}
}

func (s *Store) recomputeLatestLocked(nodeID string) {
	var best storeEntry
	found := false
	for key, e := range s.sessions {
		if key.NodeID != nodeID {
			continue
		}
		if !found || e.lastUsed.After(best.lastUsed) {
			best = e
			found = true
		}
	}
	if found {
		s.latest[nodeID] = best
	} else {
		delete(s.latest, nodeID)
	}
}

func (s *Store) Len() int {
	s.mu.Lock()
	n := len(s.sessions)
	s.mu.Unlock()
	return n
}
