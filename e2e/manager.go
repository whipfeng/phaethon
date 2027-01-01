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

const (
	ensureBackoff        = 1 * time.Second
	ensureBackoffMax     = 60 * time.Second
	ensureHandshakeLimit = 45 * time.Second
	defaultRekeyEvery    = 30 * time.Minute
	defaultRetiredTTL    = 2 * time.Minute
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
	// RekeyInterval re-handshakes live sessions older than this. 0 uses the
	// default (30m); a negative value disables rekey.
	RekeyInterval time.Duration
	// RetiredTTL keeps the previous session index open for in-flight packets.
	// 0 uses the default (2m).
	RetiredTTL time.Duration
	// OnError reports background handshake/rekey failures.
	OnError func(peer string, err error)
	// Now is injectable for tests; defaults to time.Now.
	Now func() time.Time
}

type managedSession struct {
	sess     *Session
	ready    chan struct{}
	err      error
	created  time.Time
	lastUsed time.Time
	cancel   context.CancelFunc
}

type retiredSession struct {
	sess    *Session
	expires time.Time
}

type backoffState struct {
	until time.Time
	delay time.Duration
}

// Manager caches one E2E session per peer, single-flights handshakes, rekeys
// long-lived sessions and keeps the previous index briefly for in-flight
// packets.
type Manager struct {
	cfg ManagerConfig

	mu       sync.Mutex
	sessions map[string]*managedSession
	retired  map[string][]retiredSession
	rekeying map[string]bool
	backoff  map[string]backoffState
	closed   bool
}

func NewManager(cfg ManagerConfig) *Manager {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.RekeyInterval == 0 {
		cfg.RekeyInterval = defaultRekeyEvery
	}
	if cfg.RetiredTTL == 0 {
		cfg.RetiredTTL = defaultRetiredTTL
	}
	return &Manager{
		cfg:      cfg,
		sessions: make(map[string]*managedSession),
		retired:  make(map[string][]retiredSession),
		rekeying: make(map[string]bool),
		backoff:  make(map[string]backoffState),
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
	if ctx == nil {
		ctx = context.Background()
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
	attemptCtx, cancel := context.WithCancel(ctx)
	e := &managedSession{ready: make(chan struct{}), cancel: cancel}
	m.sessions[peer] = e
	m.mu.Unlock()

	sess, err := m.dialAndHandshake(attemptCtx, peer)
	m.finishAttempt(peer, e, sess, err)
	return sess, err
}

// finishAttempt publishes one handshake result to waiters, removes the
// in-flight placeholder on failure and advances the exponential backoff.
func (m *Manager) finishAttempt(peer string, e *managedSession, sess *Session, err error) {
	m.mu.Lock()
	e.sess, e.err = sess, err
	if e.cancel != nil {
		e.cancel()
		e.cancel = nil
	}
	if e.ready != nil {
		close(e.ready)
		e.ready = nil
	}
	if err != nil {
		if cur, ok := m.sessions[peer]; ok && cur == e {
			delete(m.sessions, peer)
		}
		m.recordBackoffLocked(peer, m.cfg.Now())
	} else {
		delete(m.backoff, peer)
		e.created = m.cfg.Now()
		e.lastUsed = e.created
	}
	m.mu.Unlock()
}

func (m *Manager) recordBackoffLocked(peer string, now time.Time) {
	delay := ensureBackoff
	if b, ok := m.backoff[peer]; ok && b.delay > 0 {
		delay = b.delay * 2
	}
	if delay > ensureBackoffMax {
		delay = ensureBackoffMax
	}
	m.backoff[peer] = backoffState{until: now.Add(delay), delay: delay}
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
	_ = conn.Close()
	if err != nil {
		return nil, err
	}
	return sess, nil
}

func (m *Manager) expired(e *managedSession, now time.Time) bool {
	return m.cfg.IdleTimeout > 0 && e.ready == nil && now.Sub(e.lastUsed) > m.cfg.IdleTimeout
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
// caller and applies exponential failure backoff (1s → 2s → … → 60s) so a peer
// without E2E support does not trigger a handshake storm from the packet path.
// The in-flight placeholder is inserted under the lock before the goroutine is
// spawned, so concurrent Ensure calls never create more than one handshake
// attempt per peer.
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
	if b, ok := m.backoff[peer]; ok && m.cfg.Now().Before(b.until) {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ensureHandshakeLimit)
	e := &managedSession{ready: make(chan struct{}), cancel: cancel}
	m.sessions[peer] = e
	m.mu.Unlock()

	go func() {
		sess, err := m.dialAndHandshake(ctx, peer)
		m.finishAttempt(peer, e, sess, err)
		cancel()
		if err != nil && m.cfg.OnError != nil {
			m.cfg.OnError(peer, err)
		}
	}()
}

// Lookup returns a cached session by (peer, index), including the previous
// index kept for in-flight packets.
func (m *Manager) Lookup(nodeID string, index uint32) (*Session, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.cfg.Now()
	if e, ok := m.sessions[nodeID]; ok && e.ready == nil && e.sess != nil && e.sess.SessionIndex == index {
		e.lastUsed = now
		return e.sess, true
	}
	list := m.retired[nodeID]
	for i := len(list) - 1; i >= 0; i-- {
		if now.After(list[i].expires) {
			continue
		}
		if list[i].sess.SessionIndex == index {
			return list[i].sess, true
		}
	}
	return nil, false
}

// RekeyStale launches rekeys for sessions older than RekeyInterval.
func (m *Manager) RekeyStale(now time.Time) {
	if m.cfg.RekeyInterval < 0 {
		return
	}
	var peers []string
	m.mu.Lock()
	for peer, e := range m.sessions {
		if e.ready != nil || e.sess == nil || m.rekeying[peer] {
			continue
		}
		if now.Sub(e.created) >= m.cfg.RekeyInterval {
			m.rekeying[peer] = true
			peers = append(peers, peer)
		}
	}
	m.mu.Unlock()
	for _, peer := range peers {
		go m.rekey(peer)
	}
}

func (m *Manager) rekey(peer string) {
	cfg, err := m.cfg.ConfigForPeer(peer)
	if err != nil {
		m.finishRekey(peer, nil, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ensureHandshakeLimit)
	defer cancel()
	conn, err := m.cfg.Dial(ctx, peer)
	if err != nil {
		m.finishRekey(peer, nil, err)
		return
	}
	sess, err := Dial(conn, cfg)
	_ = conn.Close()
	m.finishRekey(peer, sess, err)
}

func (m *Manager) finishRekey(peer string, sess *Session, err error) {
	m.mu.Lock()
	delete(m.rekeying, peer)
	if err != nil {
		m.mu.Unlock()
		if m.cfg.OnError != nil {
			m.cfg.OnError(peer, err)
		}
		return
	}
	e, ok := m.sessions[peer]
	if !ok || e.ready != nil {
		m.mu.Unlock()
		return
	}
	now := m.cfg.Now()
	if e.sess != nil {
		m.retired[peer] = append(m.retired[peer], retiredSession{
			sess:    e.sess,
			expires: now.Add(m.cfg.RetiredTTL),
		})
	}
	e.sess = sess
	e.created = now
	e.lastUsed = now
	m.mu.Unlock()
}

// Sweep evicts idle sessions and expired retired indexes, then rekeys stale
// sessions.
func (m *Manager) Sweep() {
	now := m.cfg.Now()
	m.mu.Lock()
	for peer, e := range m.sessions {
		if m.expired(e, now) {
			delete(m.sessions, peer)
		}
	}
	for peer, list := range m.retired {
		keep := list[:0]
		for _, r := range list {
			if now.Before(r.expires) {
				keep = append(keep, r)
			}
		}
		if len(keep) == 0 {
			delete(m.retired, peer)
		} else {
			m.retired[peer] = keep
		}
	}
	m.mu.Unlock()
	m.RekeyStale(now)
}

// Close drops a cached session (the transport is owned by the caller). An
// in-flight handshake is cancelled but keeps its placeholder until it finishes,
// so a new Ensure cannot overlap with an attempt that has not failed yet.
func (m *Manager) Close(peer string) {
	m.mu.Lock()
	if e, ok := m.sessions[peer]; ok {
		if e.ready != nil {
			if e.cancel != nil {
				e.cancel()
			}
		} else {
			delete(m.sessions, peer)
		}
	}
	m.mu.Unlock()
}

// CloseAll drops every cached session and rejects new ones.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	m.closed = true
	for _, e := range m.sessions {
		if e.ready != nil && e.cancel != nil {
			e.cancel()
		}
	}
	m.sessions = make(map[string]*managedSession)
	m.retired = make(map[string][]retiredSession)
	m.mu.Unlock()
}
