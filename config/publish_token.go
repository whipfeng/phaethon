package config

import "time"

const (
	// PublishSourceMapping means the entry renders one local inbound mapping.
	PublishSourceMapping = "mapping"
	// PublishSourceSubscription means the entry renders one node from a
	// subscription this node already pulls.
	PublishSourceSubscription = "subscription"
	// PublishSourceProxy means the entry carries a fully self-contained proxy
	// definition (no local mapping or subscription lookup).
	PublishSourceProxy = "proxy"
)

// PublishEntry is one node in a published subscription. The four switches are
// always explicit on the wire; source credentials/ports are looked up live so
// editing the underlying mapping or subscription needs no republish.
type PublishEntry struct {
	Name       string `json:"name"`        // output node name
	SourceKind string `json:"source_kind"` // "mapping" | "subscription" | "proxy"
	SourceRef  string `json:"source_ref"`  // mapping name, or subscription name
	NodeRef    string `json:"node_ref"`    // node name inside the subscription; empty for mappings
	// Direct proxy fields (SourceKind=proxy). Mapping/subscription entries
	// ignore them and read credentials from their live source instead.
	Type     string `json:"type,omitempty"`
	URL      string `json:"url,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	P2P      bool   `json:"p2p"`
	P2PUDP   bool   `json:"p2p-udp"`
	V2       bool   `json:"v2"`
	UDP      bool   `json:"udp"`
	// SkipCertVerify publishes a carrier without verifying its TLS certificate.
	// Mapping-sourced trojan listeners use a self-signed/mesh-CA certificate, so
	// consumers need this to dial them at all; P2P identity mTLS still
	// authenticates the node.
	SkipCertVerify bool   `json:"skip-cert-verify,omitempty"`
	Server         string `json:"server,omitempty"` // override advertised host; empty = <nodeid>.phn
	Port           int    `json:"port,omitempty"`   // override advertised port; 0 = source port
	Sni            string `json:"sni,omitempty"`    // override TLS SNI; empty = source/derived
}

// PublishToken is both the credential and the publish configuration: one token
// renders one view. Multiple views require multiple tokens.
type PublishToken struct {
	ID         string         `json:"id"` // SHA-256(token) hex; set by the store
	Name       string         `json:"name"`
	Holder     string         `json:"holder,omitempty"` // node that owns the token/entries
	Prefix     string         `json:"prefix"`           // plaintext prefix for identification
	Enabled    bool           `json:"enabled"`
	ExpiresAt  *time.Time     `json:"expires_at,omitempty"`
	CreatedAt  time.Time      `json:"created_at"`
	LastUsedAt *time.Time     `json:"last_used_at,omitempty"`
	Entries    []PublishEntry `json:"entries"`
}

// Expired reports whether the token is past its expiry at now.
func (t *PublishToken) Expired(now time.Time) bool {
	return t != nil && t.ExpiresAt != nil && !now.Before(*t.ExpiresAt)
}

// IsUsable reports whether the token may serve a request at now. Disabled,
// expired and unknown tokens are all indistinguishable to callers.
func (t *PublishToken) IsUsable(now time.Time) bool {
	return t != nil && t.Enabled && !t.Expired(now)
}
