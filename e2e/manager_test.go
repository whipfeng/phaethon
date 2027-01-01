package e2e

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestManagerCachesAndSingleFlights(t *testing.T) {
	caKey, ca := newCA(t)
	certA := issueCert(t, caKey, ca, "nodeA")
	certB := issueCert(t, caKey, ca, "nodeB")
	pool := x509Pool(ca)

	var dials atomic.Int32
	serverCfg := HandshakeConfig{Certificate: certB, RootCAs: pool, ExpectedPeer: "nodeA"}
	dial := func(ctx context.Context, peer string) (net.Conn, error) {
		dials.Add(1)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		go func() {
			// Close the listener only after Accept returns: closing it right
			// after Dial races with the goroutine and makes Accept fail, which
			// shows up as a broken-pipe handshake.
			defer ln.Close()
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = Accept(c, serverCfg)
		}()
		c, err := net.Dial("tcp", ln.Addr().String())
		return c, err
	}

	clientCfg := HandshakeConfig{Certificate: certA, RootCAs: pool, ExpectedPeer: "nodeB"}
	mgr := NewManager(ManagerConfig{
		Dial:          dial,
		ConfigForPeer: func(string) (HandshakeConfig, error) { return clientCfg, nil },
	})

	s1, err := mgr.Get(context.Background(), "nodeB")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if s1.PeerNodeID != "nodeB" {
		t.Fatalf("peer: %q", s1.PeerNodeID)
	}
	if _, err := mgr.Get(context.Background(), "nodeB"); err != nil {
		t.Fatalf("get cached: %v", err)
	}
	if got, ok := mgr.Peek("nodeB"); !ok || got != s1 {
		t.Fatal("Peek did not return the cached session")
	}
	if dials.Load() != 1 {
		t.Fatalf("dials=%d want 1", dials.Load())
	}

	// Concurrent callers must share the cached session, not dial again.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := mgr.Get(context.Background(), "nodeB"); err != nil {
				t.Errorf("concurrent get: %v", err)
			}
		}()
	}
	wg.Wait()
	if dials.Load() != 1 {
		t.Fatalf("dials after concurrent=%d want 1", dials.Load())
	}
	if got, ok := mgr.Lookup("nodeB", s1.SessionIndex); !ok || got != s1 {
		t.Fatal("Lookup did not return the cached client session")
	}
	if _, ok := mgr.Lookup("nodeB", s1.SessionIndex+1); ok {
		t.Fatal("Lookup matched a wrong session index")
	}

	mgr.Close("nodeB")
	if _, err := mgr.Get(context.Background(), "nodeB"); err != nil {
		t.Fatalf("get after close: %v", err)
	}
	if dials.Load() != 2 {
		t.Fatalf("dials after close=%d want 2", dials.Load())
	}
}

func TestManagerEnsureBackoff(t *testing.T) {
	var dials atomic.Int32
	now := time.Unix(1000, 0)
	mgr := NewManager(ManagerConfig{
		Dial: func(context.Context, string) (net.Conn, error) {
			dials.Add(1)
			return nil, errors.New("refused")
		},
		ConfigForPeer: func(string) (HandshakeConfig, error) { return HandshakeConfig{}, nil },
		Now:           func() time.Time { return now },
	})

	mgr.Ensure("nodeB")
	deadline := time.Now().Add(2 * time.Second)
	for dials.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if dials.Load() != 1 {
		t.Fatalf("ensure dials=%d want 1", dials.Load())
	}

	// Backoff: a second Ensure while the failure is fresh must not dial.
	mgr.Ensure("nodeB")
	time.Sleep(50 * time.Millisecond)
	if dials.Load() != 1 {
		t.Fatalf("backoff dials=%d want 1", dials.Load())
	}

	now = now.Add(ensureBackoff + time.Second)
	mgr.Ensure("nodeB")
	deadline = time.Now().Add(2 * time.Second)
	for dials.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if dials.Load() != 2 {
		t.Fatalf("post-backoff dials=%d want 2", dials.Load())
	}
}

func waitEnsureDials(t *testing.T, dials *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for dials.Load() < want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := dials.Load(); got != want {
		t.Fatalf("dials=%d want %d", got, want)
	}
}

func waitEnsureIdle(t *testing.T, mgr *Manager, peer string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		mgr.mu.Lock()
		_, busy := mgr.sessions[peer]
		mgr.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("in-flight handshake placeholder for %s not cleared", peer)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestManagerEnsureSingleFlightConcurrent(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var dials atomic.Int32
	now := time.Unix(1000, 0)
	mgr := NewManager(ManagerConfig{
		Dial: func(context.Context, string) (net.Conn, error) {
			if dials.Add(1) == 1 {
				started <- struct{}{}
			}
			<-release
			return nil, errors.New("refused")
		},
		ConfigForPeer: func(string) (HandshakeConfig, error) { return HandshakeConfig{}, nil },
		Now:           func() time.Time { return now },
	})

	mgr.Ensure("nodeB")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("dial did not start")
	}
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mgr.Ensure("nodeB")
		}()
	}
	wg.Wait()
	time.Sleep(50 * time.Millisecond)
	if dials.Load() != 1 {
		t.Fatalf("concurrent Ensure dials=%d want 1", dials.Load())
	}
	close(release)
	waitEnsureIdle(t, mgr, "nodeB")
	mgr.Ensure("nodeB")
	time.Sleep(50 * time.Millisecond)
	if dials.Load() != 1 {
		t.Fatalf("backoff dials=%d want 1", dials.Load())
	}
}

func TestManagerEnsureExponentialBackoff(t *testing.T) {
	var dials atomic.Int32
	now := time.Unix(1000, 0)
	mgr := NewManager(ManagerConfig{
		Dial: func(context.Context, string) (net.Conn, error) {
			dials.Add(1)
			return nil, errors.New("refused")
		},
		ConfigForPeer: func(string) (HandshakeConfig, error) { return HandshakeConfig{}, nil },
		Now:           func() time.Time { return now },
	})

	mgr.Ensure("nodeB")
	waitEnsureDials(t, &dials, 1)
	waitEnsureIdle(t, mgr, "nodeB")

	for i := 0; i < 7; i++ {
		delay := ensureBackoff << i
		if delay > ensureBackoffMax {
			delay = ensureBackoffMax
		}
		// Before the backoff expires, Ensure must be a no-op.
		now = now.Add(delay - time.Millisecond)
		mgr.Ensure("nodeB")
		time.Sleep(20 * time.Millisecond)
		if got := dials.Load(); got != int32(i+1) {
			t.Fatalf("step %d: early Ensure dialed: dials=%d want %d", i, got, i+1)
		}
		// Once expired, the next Ensure dials exactly once more.
		now = now.Add(time.Millisecond)
		mgr.Ensure("nodeB")
		waitEnsureDials(t, &dials, int32(i+2))
		waitEnsureIdle(t, mgr, "nodeB")
	}
}

func TestManagerRekeyAndRetired(t *testing.T) {
	caKey, ca := newCA(t)
	certA := issueCert(t, caKey, ca, "nodeA")
	certB := issueCert(t, caKey, ca, "nodeB")
	pool := x509Pool(ca)

	var dials atomic.Int32
	serverCfg := HandshakeConfig{Certificate: certB, RootCAs: pool, ExpectedPeer: "nodeA"}
	dial := func(ctx context.Context, peer string) (net.Conn, error) {
		dials.Add(1)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		go func() {
			// Close the listener only after Accept returns: closing it right
			// after Dial races with the goroutine and makes Accept fail, which
			// shows up as a broken-pipe handshake.
			defer ln.Close()
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = Accept(c, serverCfg)
		}()
		c, err := net.Dial("tcp", ln.Addr().String())
		return c, err
	}

	now := time.Unix(1000, 0)
	clientCfg := HandshakeConfig{Certificate: certA, RootCAs: pool, ExpectedPeer: "nodeB"}
	mgr := NewManager(ManagerConfig{
		Dial:          dial,
		ConfigForPeer: func(string) (HandshakeConfig, error) { return clientCfg, nil },
		RekeyInterval: time.Minute,
		RetiredTTL:    time.Minute,
		Now:           func() time.Time { return now },
	})

	s1, err := mgr.Get(context.Background(), "nodeB")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	old := s1.SessionIndex

	now = now.Add(2 * time.Minute)
	mgr.Sweep()

	deadline := time.Now().Add(3 * time.Second)
	var s2 *Session
	for time.Now().Before(deadline) {
		if cur, ok := mgr.Peek("nodeB"); ok && cur.SessionIndex != old {
			s2 = cur
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if s2 == nil {
		t.Fatal("session was not rekeyed")
	}
	if _, ok := mgr.Lookup("nodeB", old); !ok {
		t.Fatal("previous session index not kept for in-flight packets")
	}
	if dials.Load() < 2 {
		t.Fatalf("dials=%d want >=2", dials.Load())
	}

	now = now.Add(2 * time.Minute)
	mgr.Sweep()
	if _, ok := mgr.Lookup("nodeB", old); ok {
		t.Fatal("retired session did not expire")
	}
}

func TestManagerIdleSweep(t *testing.T) {
	caKey, ca := newCA(t)
	certA := issueCert(t, caKey, ca, "nodeA")
	certB := issueCert(t, caKey, ca, "nodeB")
	pool := x509Pool(ca)

	var dials atomic.Int32
	serverCfg := HandshakeConfig{Certificate: certB, RootCAs: pool, ExpectedPeer: "nodeA"}
	dial := func(ctx context.Context, peer string) (net.Conn, error) {
		dials.Add(1)
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		go func() {
			defer ln.Close()
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = Accept(c, serverCfg)
		}()
		c, err := net.Dial("tcp", ln.Addr().String())
		return c, err
	}

	now := time.Unix(1000, 0)
	clientCfg := HandshakeConfig{Certificate: certA, RootCAs: pool, ExpectedPeer: "nodeB"}
	mgr := NewManager(ManagerConfig{
		Dial:          dial,
		ConfigForPeer: func(string) (HandshakeConfig, error) { return clientCfg, nil },
		IdleTimeout:   time.Minute,
		Now:           func() time.Time { return now },
	})

	if _, err := mgr.Get(context.Background(), "nodeB"); err != nil {
		t.Fatalf("get: %v", err)
	}
	now = now.Add(30 * time.Second)
	if _, err := mgr.Get(context.Background(), "nodeB"); err != nil {
		t.Fatalf("get refresh: %v", err)
	}
	now = now.Add(2 * time.Minute)
	mgr.Sweep()
	if _, err := mgr.Get(context.Background(), "nodeB"); err != nil {
		t.Fatalf("get after sweep: %v", err)
	}
	if dials.Load() != 2 {
		t.Fatalf("dials=%d want 2", dials.Load())
	}
}
