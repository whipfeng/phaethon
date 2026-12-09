package e2e

import "sync"

type sessionKey struct {
	NodeID string
	Index  uint32
}

// Store keeps sessions accepted on the E2E control listener so the data plane
// can open packets by (ingress node, session index).
type Store struct {
	mu       sync.RWMutex
	sessions map[sessionKey]*Session
	latest   map[string]*Session
}

func NewStore() *Store {
	return &Store{
		sessions: make(map[sessionKey]*Session),
		latest:   make(map[string]*Session),
	}
}

func (s *Store) Put(sess *Session) {
	if sess == nil || sess.PeerNodeID == "" {
		return
	}
	s.mu.Lock()
	s.sessions[sessionKey{NodeID: sess.PeerNodeID, Index: sess.SessionIndex}] = sess
	s.latest[sess.PeerNodeID] = sess
	s.mu.Unlock()
}

// Latest returns the most recent accepted session for a peer, used to seal
// return traffic without a second handshake.
func (s *Store) Latest(nodeID string) (*Session, bool) {
	s.mu.RLock()
	sess, ok := s.latest[nodeID]
	s.mu.RUnlock()
	return sess, ok
}

func (s *Store) Lookup(nodeID string, index uint32) (*Session, bool) {
	s.mu.RLock()
	sess, ok := s.sessions[sessionKey{NodeID: nodeID, Index: index}]
	s.mu.RUnlock()
	return sess, ok
}

func (s *Store) Remove(nodeID string, index uint32) {
	s.mu.Lock()
	key := sessionKey{NodeID: nodeID, Index: index}
	delete(s.sessions, key)
	if cur, ok := s.latest[nodeID]; ok && cur.SessionIndex == index {
		delete(s.latest, nodeID)
	}
	s.mu.Unlock()
}

func (s *Store) Len() int {
	s.mu.RLock()
	n := len(s.sessions)
	s.mu.RUnlock()
	return n
}
