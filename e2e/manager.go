package e2e

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"
)

// Dialer opens a transport connection to another node (usually a mesh control
// stream). It must return a full-duplex net.Conn.
type Dialer func(ctx context.Context, peer string) (net.Conn, error)

var (
	ErrNoDialer = errors.New("e2e: manager has no dialer")
	ErrNoConfig = errors.New("e2e: manager has no handshake config")
)

// ManagerConfig wires the session manager to the mesh.
type ManagerConfig struct {
	// Dial opens a stream to peer.
	Dial Dialer
	// ConfigForPeer builds the local handshake config for a peer (certificate,
	// CA pool, expected CN, roster verifier).
	ConfigForPeer func(peer string) (HandshakeConfig, error)
	// IdleTimeout closes sessions unused for this long. 0 disables eviction.
	IdleTimeout time.Duration
	// Now is injectable for tests; defaults to time.Now.
	Now func() time.Time
}

type managedSession struct {
	sess     *Session
	ready    chan struct{}
	err      error
	lastUsed time.Time
}

// Manager caches one E2E session per peer and single-flights handshakes.
const ensureBackoff = 5 * time.Second

type Manager struct {
	cfg ManagerConfig

	mu       sync.Mutex
	sessions map[string]*managedSession
	backoff  map[string]time.Time
	closed   bool
}

func NewManager(cfg ManagerConfig) *Manager {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Manager{
		cfg:      cfg,
		sessions: make(map[string]*managedSession),
		backoff:  make(map[string]time.Time),
	}
}

// Get returns the cached session for peer, creating one if needed. Concurrent
// callers share a single handshake.
func (m *Manager) Get(ctx context.Context, peer string) (*Session, error) {
	if m.cfg.Dial == nil {
		return nil, ErrNoDialer
	}
	if m.cfg.ConfigForPeer == nil {
		return nil, ErrNoConfig
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, context.Canceled
	}
	now := m.cfg.Now()
	if e, ok := m.sessions[peer]; ok {
		if e.ready == nil {
			if m.expired(e, now) {
				delete(m.sessions, peer)
			} else {
				e.lastUsed = now
				s := e.sess
				m.mu.Unlock()
				return s, nil
			}
		} else {
			ch := e.ready
			m.mu.Unlock()
			select {
			case <-ch:
				m.mu.Lock()
				s, err := e.sess, e.err
				m.mu.Unlock()
				return s, err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	e := &managedSession{ready: make(chan struct{})}
	m.sessions[peer] = e
	m.mu.Unlock()

	sess, err := m.dialAndHandshake(ctx, peer)

	m.mu.Lock()
	e.sess, e.err = sess, err
	close(e.ready)
	e.ready = nil
	if err != nil {
		delete(m.sessions, peer)
	} else {
		e.lastUsed = m.cfg.Now()
	}
	m.mu.Unlock()
	return sess, err
}

func (m *Manager) dialAndHandshake(ctx context.Context, peer string) (*Session, error) {
	conn, err := m.cfg.Dial(ctx, peer)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	cfg, err := m.cfg.ConfigForPeer(peer)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	sess, err := Dial(conn, cfg)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	// The control connection only carries the handshake; session keys are
	// independent of it.
	_ = conn.Close()
	return sess, nil
}

func (m *Manager) expired(e *managedSession, now time.Time) bool {
	return m.cfg.IdleTimeout > 0 && e.ready == nil && now.Sub(e.lastUsed) > m.cfg.IdleTimeout
}

// Sweep drops sessions idle longer than IdleTimeout.
func (m *Manager) Sweep() {
	if m.cfg.IdleTimeout <= 0 {
		return
	}
	now := m.cfg.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for peer, e := range m.sessions {
		if m.expired(e, now) {
			delete(m.sessions, peer)
		}
	}
}

// Peek returns a ready cached session without dialing.
func (m *Manager) Peek(peer string) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.sessions[peer]
	if !ok || e.ready != nil || e.sess == nil {
		return nil, false
	}
	e.lastUsed = m.cfg.Now()
	return e.sess, true
}

// Ensure starts (or joins) a background handshake for peer. It never blocks the
// caller and applies a short failure backoff so a peer without E2E support does
// not trigger a handshake storm from the packet path.
func (m *Manager) Ensure(peer string) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	if _, ok := m.sessions[peer]; ok { // ready or in-flight
		m.mu.Unlock()
		return
	}
	if until, ok := m.backoff[peer]; ok && m.cfg.Now().Before(until) {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	go func() {
		_, err := m.Get(context.Background(), peer)
		m.mu.Lock()
		if err != nil {
			m.backoff[peer] = m.cfg.Now().Add(ensureBackoff)
		} else {
			delete(m.backoff, peer)
		}
		m.mu.Unlock()
	}()
}

// Lookup returns a cached client-side session by (peer, index). It is used by
// the data plane to open return traffic.
func (m *Manager) Lookup(nodeID string, index uint32) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.sessions[nodeID]
	if !ok || e.ready != nil || e.sess == nil {
		return nil, false
	}
	if e.sess.SessionIndex != index {
		return nil, false
	}
	e.lastUsed = m.cfg.Now()
	return e.sess, true
}

// Close drops a cached session (the transport is owned by the caller).
func (m *Manager) Close(peer string) {
	m.mu.Lock()
	delete(m.sessions, peer)
	m.mu.Unlock()
}

// CloseAll drops every cached session and rejects new ones.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	m.closed = true
	m.sessions = make(map[string]*managedSession)
	m.mu.Unlock()
}
