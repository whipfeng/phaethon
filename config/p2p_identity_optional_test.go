package config

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestP2PIdentityOptionalInheritance locks the two-phase policy: nil inherits
// the node-level mode, while explicit true/false overrides it.
func TestP2PIdentityOptionalInheritance(t *testing.T) {
	old := P2PIdentityOptionalDefault()
	SetP2PIdentityOptionalDefault(false)
	t.Cleanup(func() { SetP2PIdentityOptionalDefault(old) })

	p := &Proxy{}
	if p.P2PIdentityOptional != nil || p.IsP2PIdentityOptional() {
		t.Fatal("nil Proxy policy must inherit required node mode")
	}
	m := &Mapping{}
	if m.P2PIdentityOptional != nil || m.IsP2PIdentityOptional() {
		t.Fatal("nil Mapping policy must inherit required node mode")
	}
	var nilProxy *Proxy
	var nilMapping *Mapping
	if nilProxy.IsP2PIdentityOptional() || nilMapping.IsP2PIdentityOptional() {
		t.Fatal("nil receivers must inherit required node mode")
	}

	SetP2PIdentityOptionalDefault(true)
	if !p.IsP2PIdentityOptional() || !m.IsP2PIdentityOptional() {
		t.Fatal("nil policy must inherit optional migration mode")
	}
	p.P2PIdentityOptional = boolPtr(false)
	m.P2PIdentityOptional = boolPtr(false)
	if p.IsP2PIdentityOptional() || m.IsP2PIdentityOptional() {
		t.Fatal("explicit false must force required")
	}
}

// TestP2PIdentityOptionalSerialization verifies the wire key on both JSON and
// YAML and that the true value round-trips.
func TestP2PIdentityOptionalSerialization(t *testing.T) {
	p := &Proxy{Name: "n", Type: ProxyTROJAN, P2PIdentityOptional: boolPtr(true)}
	js, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("json marshal: %v", err)
	}
	if !strings.Contains(string(js), `"p2p-identity-optional":true`) {
		t.Fatalf("json key missing: %s", js)
	}
	var back Proxy
	if err := json.Unmarshal(js, &back); err != nil {
		t.Fatalf("json unmarshal: %v", err)
	}
	if !back.IsP2PIdentityOptional() {
		t.Fatal("json round-trip lost p2p-identity-optional")
	}

	ys, err := yaml.Marshal(p)
	if err != nil {
		t.Fatalf("yaml marshal: %v", err)
	}
	if !strings.Contains(string(ys), "p2p-identity-optional: true") {
		t.Fatalf("yaml key missing: %s", ys)
	}

	m := &Mapping{Name: "m", Type: ProxyTROJAN, P2PIdentityOptional: boolPtr(true)}
	ys, err = yaml.Marshal(m)
	if err != nil {
		t.Fatalf("yaml marshal mapping: %v", err)
	}
	if !strings.Contains(string(ys), "p2p-identity-optional: true") {
		t.Fatalf("mapping yaml key missing: %s", ys)
	}
}

// TestP2PIdentityOptionalOverride documents that a local override can force
// required (false) even when a subscription published optional (true), so a
// consumer's local required policy always wins.
func TestP2PIdentityOptionalOverride(t *testing.T) {
	old := P2PIdentityOptionalDefault()
	SetP2PIdentityOptionalDefault(false)
	t.Cleanup(func() { SetP2PIdentityOptionalDefault(old) })
	published := &Proxy{Name: "n", Type: ProxyTROJAN, P2PIdentityOptional: boolPtr(true)}
	if published.WithOverride(LinkOverride{}).IsP2PIdentityOptional() {
		t.Fatal("subscription-provided optional must be ignored without a local override")
	}
	required := false
	eff := published.WithOverride(LinkOverride{P2PIdentityOptional: &required})
	if eff.IsP2PIdentityOptional() {
		t.Fatal("local required override must beat subscription-provided optional")
	}
	if !published.IsP2PIdentityOptional() {
		t.Fatal("WithOverride must not mutate the source proxy")
	}
	optional := true
	eff = (&Proxy{Name: "n", Type: ProxyTROJAN}).WithOverride(LinkOverride{P2PIdentityOptional: &optional})
	if !eff.IsP2PIdentityOptional() {
		t.Fatal("local optional override not applied")
	}
	if (LinkOverride{}).IsZero() != true {
		t.Fatal("empty override must be zero")
	}
	if (LinkOverride{P2PIdentityOptional: &optional}).IsZero() {
		t.Fatal("override carrying p2p-identity-optional must not be zero")
	}
}
