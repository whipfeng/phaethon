package main

import (
	"path/filepath"
	"testing"

	"phaethon/config"
	"phaethon/db"
)

func boolPtr(v bool) *bool { return &v }

func initPeerTestDB(t *testing.T) {
	t.Helper()
	if err := db.Init(filepath.Join(t.TempDir(), "peer-test.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
}

func TestProxyEndpointKey(t *testing.T) {
	a := &config.Proxy{Type: "socks5", Server: "1.2.3.4", Port: 443, Password: "p"}
	b := &config.Proxy{Type: "SOCKS5", Server: "1.2.3.4", Port: 443, Password: "p"}
	if proxyEndpointKey(a) != proxyEndpointKey(b) {
		t.Fatalf("endpoint key must be case-insensitive: %q != %q", proxyEndpointKey(a), proxyEndpointKey(b))
	}
	c := &config.Proxy{Type: "socks5", Server: "1.2.3.4", Port: 8443, Password: "p"}
	if proxyEndpointKey(a) == proxyEndpointKey(c) {
		t.Fatalf("different ports must not share an endpoint key")
	}
	if got := proxyEndpointKey(&config.Proxy{Type: "socks5"}); got != "" {
		t.Fatalf("server-less proxy must have no endpoint key, got %q", got)
	}
}

func TestDesiredSubscriptionPeers(t *testing.T) {
	initPeerTestDB(t)

	// A local P2P proxy owns its name and its endpoint.
	if err := db.PutProxy(&config.Proxy{
		Name: "local", Type: "socks5", Server: "10.0.0.1", Port: 443,
		Password: "pw", P2P: boolPtr(true),
	}); err != nil {
		t.Fatalf("put local proxy: %v", err)
	}
	if err := db.PutSubscription(&config.Subscription{Name: "s", URL: "https://example.com/sub"}); err != nil {
		t.Fatalf("put subscription: %v", err)
	}
	if err := db.PutSubscriptionNodes("s", map[string]*config.Proxy{
		// Same endpoint as the local proxy: deduped, no second session.
		"dup": {Name: "dup", Type: "socks5", Server: "10.0.0.1", Port: 443, Password: "pw", P2P: boolPtr(true)},
		// Same name as a local P2P proxy: local identity wins.
		"local": {Name: "local", Type: "socks5", Server: "10.0.0.2", Port: 443, Password: "pw2", P2P: boolPtr(true)},
		// Unique node: expected to start.
		"peer": {Name: "peer", Type: "trojan", Server: "10.0.0.3", Port: 443, Password: "pw3", P2P: boolPtr(true)},
		// P2P disabled on the node: not a peer.
		"off": {Name: "off", Type: "trojan", Server: "10.0.0.4", Port: 443, Password: "pw4", P2P: boolPtr(false)},
	}); err != nil {
		t.Fatalf("put nodes: %v", err)
	}

	desired, localNames := desiredSubscriptionPeers()
	if !localNames["local"] {
		t.Fatalf("local P2P proxy must be reported as a local name")
	}
	if len(desired) != 1 {
		t.Fatalf("desired = %v, want only peer", desired)
	}
	if _, ok := desired["peer"]; !ok {
		t.Fatalf("expected peer in desired set: %v", desired)
	}
	if _, ok := desired["dup"]; ok {
		t.Fatalf("endpoint duplicate must be deduped")
	}
	if _, ok := desired["local"]; ok {
		t.Fatalf("subscription node must not steal a local proxy name")
	}
	if _, ok := desired["off"]; ok {
		t.Fatalf("p2p-disabled node must not start a peer")
	}
}
