package admin

import (
	"strings"
	"testing"

	"phaethon/config"
)

func TestProxyProtocolFieldsShowsProtocolSpecificValues(t *testing.T) {
	mtu := 1400
	p := &config.Proxy{
		Name: "H1", Type: config.ProxyH_TUNNEL, Server: "h.example", Port: 443,
		URL: "https://h.example/tunnel", SkipCertVerify: true, Password: "secret-password",
		PathMTU: &mtu,
	}
	fields := proxyProtocolFields(p)
	got := map[string]string{}
	for _, f := range fields {
		got[f.Key] = f.Value
		if strings.Contains(f.Value, "secret-password") {
			t.Fatalf("protocol fields leaked password: %+v", f)
		}
	}
	if got["url"] != "https://h.example/tunnel" {
		t.Fatalf("h_tunnel url field = %q, want URL", got["url"])
	}
	if got["skip-cert-verify"] != "true" || got["path-mtu"] != "1400" {
		t.Fatalf("missing common fields: %+v", got)
	}
}

func TestProxyProtocolFieldsVLESS(t *testing.T) {
	p := &config.Proxy{
		Type: config.ProxyVLESS, Flow: "xtls-rprx-vision", Transport: "ws",
		WSOpts:      &config.ProxyWSOpts{Path: "/ws", Headers: map[string]string{"Host": "cdn.example"}},
		RealityOpts: map[string]string{"public-key": "pub", "short-id": "sid"},
		ALPN:        []string{"h2", "http/1.1"}, Fingerprint: "chrome",
	}
	got := map[string]string{}
	for _, f := range proxyProtocolFields(p) {
		got[f.Key] = f.Value
	}
	for k, want := range map[string]string{
		"flow": "xtls-rprx-vision", "network": "ws", "ws-path": "/ws",
		"ws-host": "cdn.example", "fingerprint": "chrome",
		"alpn": "h2,http/1.1", "reality": "public-key=pub,short-id=sid",
	} {
		if got[k] != want {
			t.Fatalf("field %s = %q, want %q (all=%v)", k, got[k], want, got)
		}
	}
}
