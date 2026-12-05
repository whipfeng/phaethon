package config

import "testing"

func TestSetNodesAppliesOverrides(t *testing.T) {
	published := []*Proxy{
		{Name: "a", Type: ProxyTROJAN, Server: "1.1.1.1", Port: 443},
		{Name: "b", Type: ProxyTROJAN, Server: "2.2.2.2", Port: 443, P2P: boolPtr(true)},
	}
	sub := &Subscription{
		Name: "sub",
		Overrides: map[string]LinkOverride{
			"a": {P2P: boolPtr(true), P2PUDP: boolPtr(true), V2: boolPtr(true), UDP: boolPtr(true)},
			"b": {P2P: boolPtr(false)},
		},
	}
	sub.SetNodes(published)

	a := sub.SubProxies["a"]
	if !a.IsP2P() || !a.IsP2PUDP() || !a.IsV2() || !a.IsUDP() {
		t.Fatalf("node a overrides not applied: %+v", a)
	}
	b := sub.SubProxies["b"]
	if b.IsP2P() {
		t.Fatalf("node b override must force p2p off: %+v", b)
	}
	// The caller's persisted slice must keep the published values.
	if published[1].P2P == nil || !*published[1].P2P {
		t.Fatalf("published node mutated: %+v", published[1])
	}
}

func TestSetNodesWithoutOverrideFollowsPublished(t *testing.T) {
	published := []*Proxy{{Name: "a", Type: ProxyTROJAN, Server: "1.1.1.1", Port: 443, UDP: boolPtr(true)}}
	sub := &Subscription{Name: "sub"}
	sub.SetNodes(published)
	if !sub.SubProxies["a"].IsUDP() {
		t.Fatalf("node without override must follow published value")
	}
}

func TestSyncOverridesPrunesStaleNodes(t *testing.T) {
	sub := &Subscription{
		Name: "sub",
		Overrides: map[string]LinkOverride{
			"keep":  {P2P: boolPtr(true)},
			"stale": {UDP: boolPtr(false)},
		},
	}
	sub.SetNodes([]*Proxy{{Name: "keep", Type: ProxyTROJAN, Server: "1.1.1.1", Port: 443}})
	if !sub.SyncOverrides() {
		t.Fatal("expected SyncOverrides to report a change")
	}
	if _, ok := sub.Overrides["stale"]; ok {
		t.Fatal("stale override not pruned")
	}
	if _, ok := sub.Overrides["keep"]; !ok {
		t.Fatal("live override must be kept")
	}
	if sub.SyncOverrides() {
		t.Fatal("second SyncOverrides must be a no-op")
	}
}

func TestSetNodeOverrideClearsWhenZero(t *testing.T) {
	sub := &Subscription{Name: "sub", Overrides: map[string]LinkOverride{"a": {P2P: boolPtr(true)}}}
	sub.SetNodeOverride("a", &LinkOverride{})
	if sub.Overrides != nil {
		t.Fatalf("all-nil override must clear the map, got %+v", sub.Overrides)
	}
	sub.SetNodeOverride("a", &LinkOverride{V2: boolPtr(false)})
	if ov, ok := sub.Overrides["a"]; !ok || ov.V2 == nil || *ov.V2 {
		t.Fatalf("override not stored: %+v", sub.Overrides)
	}
}

func TestWithOverrideDoesNotMutateSource(t *testing.T) {
	p := &Proxy{Name: "a", Type: ProxyTROJAN, UDP: boolPtr(false)}
	eff := p.WithOverride(LinkOverride{UDP: boolPtr(true)})
	if !eff.IsUDP() {
		t.Fatal("effective copy must honor override")
	}
	if p.IsUDP() {
		t.Fatal("source node must not be mutated")
	}
}
