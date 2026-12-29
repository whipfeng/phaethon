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
	sawSensitivePassword := false
	for _, f := range fields {
		got[f.Key] = f.Value
		if strings.Contains(f.Value, "secret-password") {
			if f.Key != "password" || !f.Sensitive {
				t.Fatalf("password must only appear as a sensitive field: %+v", f)
			}
			sawSensitivePassword = true
		}
	}
	if !sawSensitivePassword {
		t.Fatal("expected password to be exposed as a sensitive field with eye toggle")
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

func TestMappingProtocolFields(t *testing.T) {
	m := &config.Mapping{
		Name: "M1", Type: "trojan", Port: 443, Password: "pw", Sni: "sni.example",
		Username: "u1", DstHost: "dst.example", DstPort: 8443,
		ReverseAddress: "rev.example:9000", ReverseProxy: "via1", ReverseMaxConnections: 5,
	}
	got := map[string]proxyField{}
	for _, f := range mappingProtocolFields(m) {
		got[f.Key] = f
	}
	if got["sni"].Value != "sni.example" || got["username"].Value != "u1" {
		t.Fatalf("missing mapping fields: %+v", got)
	}
	if got["dst"].Value != "dst.example:8443" {
		t.Fatalf("dst field = %q", got["dst"].Value)
	}
	if got["reverse-address"].Value != "rev.example:9000" || got["reverse-max-connections"].Value != "5" {
		t.Fatalf("missing reverse fields: %+v", got)
	}
	if pw, ok := got["password"]; !ok || !pw.Sensitive || pw.Value != "pw" {
		t.Fatalf("password must be sensitive: %+v", pw)
	}
}
