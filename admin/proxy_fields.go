package admin

import (
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	"phaethon/config"
)

// proxyField is one protocol-specific field rendered next to a proxy in the
// console (proxy list, subscription node expand, publish detail). Keys are
// stable technical names; secrets are never included (passwords/UUIDs/keys are
// shown only in edit modals or masked columns).
type proxyField struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	Sensitive bool   `json:"sensitive,omitempty"`
}

// proxyProtocolFields extracts the non-empty protocol-specific fields of a
// proxy in a deterministic order. It is the single source shared by the proxy
// table template and the JSON APIs feeding expanded detail views.
func proxyProtocolFields(p *config.Proxy) []proxyField {
	if p == nil {
		return nil
	}
	fields := make([]proxyField, 0, 16)
	add := func(k, v string) {
		v = strings.TrimSpace(v)
		if v != "" {
			fields = append(fields, proxyField{Key: k, Value: v})
		}
	}
	addSecret := func(k, v string) {
		if v != "" {
			fields = append(fields, proxyField{Key: k, Value: v, Sensitive: true})
		}
	}
	add("url", p.URL)
	add("flow", p.Flow)
	add("network", p.Transport)
	wsPath := p.WSPath
	if wsPath == "" && p.WSOpts != nil {
		wsPath = p.WSOpts.Path
	}
	add("ws-path", wsPath)
	wsHost := p.WSHost
	if wsHost == "" && p.WSOpts != nil {
		wsHost = p.WSOpts.Headers["Host"]
	}
	add("ws-host", wsHost)
	if p.WSOpts != nil && len(p.WSOpts.Headers) > 0 {
		keys := make([]string, 0, len(p.WSOpts.Headers))
		for k := range p.WSOpts.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, p.WSOpts.Headers[k]))
		}
		add("ws-headers", strings.Join(parts, ","))
	}
	add("fingerprint", p.Fingerprint)
	if len(p.RealityOpts) > 0 {
		keys := make([]string, 0, len(p.RealityOpts))
		for k := range p.RealityOpts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, p.RealityOpts[k]))
		}
		add("reality", strings.Join(parts, ","))
	}
	if len(p.ALPN) > 0 {
		add("alpn", strings.Join(p.ALPN, ","))
	}
	add("sni", p.Sni)
	add("servername", p.Servername)
	add("cipher", p.Cipher)
	add("username", p.Username)
	addSecret("password", p.Password)
	addSecret("uuid", p.UUID)
	if p.SkipCertVerify {
		add("skip-cert-verify", "true")
	}
	add("pin-sha256", p.PinSHA256)
	add("health-check-url", p.HealthCheckURL)
	add("reverse-address", p.ReverseAddress)
	if p.PathMTU != nil && *p.PathMTU > 0 {
		add("path-mtu", strconv.Itoa(*p.PathMTU))
	}
	if p.Tfo {
		add("tfo", "true")
	}
	addSecret("private-key", p.PrivateKey)
	addSecret("key-passphrase", p.PrivateKeyPassphrase)
	if p.UpBps > 0 {
		add("up-bps", strconv.FormatInt(p.UpBps, 10))
	}
	if p.DownBps > 0 {
		add("down-bps", strconv.FormatInt(p.DownBps, 10))
	}
	return fields
}

// mappingProtocolFields extracts protocol-specific fields of an inbound
// mapping for the unified Protocol column / publish detail view. Secrets
// (password) are flagged Sensitive and rendered masked with a reveal toggle.
func mappingProtocolFields(m *config.Mapping) []proxyField {
	if m == nil {
		return nil
	}
	fields := make([]proxyField, 0, 12)
	add := func(k, v string) {
		v = strings.TrimSpace(v)
		if v != "" {
			fields = append(fields, proxyField{Key: k, Value: v})
		}
	}
	add("sni", m.Sni)
	add("username", m.Username)
	if m.Password != "" {
		fields = append(fields, proxyField{Key: "password", Value: m.Password, Sensitive: true})
	}
	if strings.TrimSpace(m.ListenAddr) != "" {
		add("listen-addr", m.ListenAddr)
	}
	if strings.TrimSpace(m.DstHost) != "" {
		if m.DstPort > 0 {
			add("dst", net.JoinHostPort(m.DstHost, strconv.Itoa(m.DstPort)))
		} else {
			add("dst", m.DstHost)
		}
	}
	add("reverse-address", m.ReverseAddress)
	add("reverse-proxy", m.ReverseProxy)
	if m.ReverseMaxConnections > 0 {
		add("reverse-max-connections", strconv.Itoa(m.ReverseMaxConnections))
	}
	if m.ReverseRetryInterval > 0 {
		add("reverse-retry-interval", strconv.FormatInt(m.ReverseRetryInterval, 10))
	}
	if m.P2PIdentityOptional != nil {
		add("p2p-identity-optional", strconv.FormatBool(*m.P2PIdentityOptional))
	}
	return fields
}
