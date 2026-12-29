package admin

import (
	"fmt"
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
	Key   string `json:"key"`
	Value string `json:"value"`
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
	if p.PrivateKey != "" {
		add("private-key", "set")
	}
	if p.UpBps > 0 {
		add("up-bps", strconv.FormatInt(p.UpBps, 10))
	}
	if p.DownBps > 0 {
		add("down-bps", strconv.FormatInt(p.DownBps, 10))
	}
	return fields
}
