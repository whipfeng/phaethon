package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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

type refreshStubResolver struct{}

func (refreshStubResolver) LookupHost(context.Context, string) ([]string, error) {
	return []string{"203.0.113.1"}, nil
}

func TestRefreshSubscriptionClearsStaleResolverWhenDNSRemoved(t *testing.T) {
	initPeerTestDB(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "trojan://pw@node.example.test:443#n1\n")
	}))
	defer srv.Close()

	sub := &config.Subscription{
		Name:     "s",
		URL:      srv.URL,
		DNS:      &config.ClashDNS{ProxyServerNameserver: []string{"https://doh.example/dns-query"}},
		Resolver: refreshStubResolver{},
	}
	if err := db.PutSubscription(sub); err != nil {
		t.Fatalf("put subscription: %v", err)
	}
	if err := db.PutSubscriptionNodes("s", map[string]*config.Proxy{
		"n1": {Name: "n1", Type: config.ProxyTROJAN, Server: "node.example.test", Port: 443},
	}); err != nil {
		t.Fatalf("put nodes: %v", err)
	}

	if err := refreshSubscription(sub); err != nil {
		t.Fatalf("refreshSubscription: %v", err)
	}
	if sub.DNS != nil || sub.Resolver != nil {
		t.Fatalf("stale DNS/resolver kept after provider removed dns: dns=%+v resolver=%#v", sub.DNS, sub.Resolver)
	}
	got, err := db.GetSubscription("s")
	if err != nil || got == nil {
		t.Fatalf("reload subscription: %v", err)
	}
	if got.DNS != nil {
		t.Fatalf("stale DNS persisted in DB: %+v", got.DNS)
	}
	p := sub.SubProxies["n1"]
	if p == nil {
		t.Fatalf("refreshed node missing: %+v", sub.SubProxies)
	}
	if p.ServerResolver != nil {
		t.Fatalf("refreshed node kept stale resolver: %#v", p.ServerResolver)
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
