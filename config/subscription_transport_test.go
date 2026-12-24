package config

import "testing"

func TestParseAnyTLSURI(t *testing.T) {
	p, err := parseURI("anytls://secret@example.com:8443?sni=tls.example.com&insecure=1#node-a")
	if err != nil {
		t.Fatalf("parse anytls: %v", err)
	}
	if p == nil || p.Type != ProxyANYTLS {
		t.Fatalf("unexpected proxy: %#v", p)
	}
	if p.Password != "secret" || p.Server != "example.com" || p.Port != 8443 {
		t.Fatalf("fields mismatch: %#v", p)
	}
	if !p.SkipCertVerify || p.Sni != "tls.example.com" {
		t.Fatalf("tls options mismatch: %#v", p)
	}
}

func TestParseAnyTLSPasswordUserinfo(t *testing.T) {
	p, err := parseURI("anytls://user:pa%3Ass@example.com:8443?sni=tls.example.com#node-b")
	if err != nil {
		t.Fatalf("parse anytls: %v", err)
	}
	// AnyTLS hashes the whole userinfo (reference client uses URL.User.String());
	// a password containing ':' must not be truncated to the username part.
	if p.Password != "user:pa%3Ass" {
		t.Fatalf("password = %q, want %q", p.Password, "user:pa%3Ass")
	}
}

func TestParseClashAnyTLS(t *testing.T) {
	yaml := `
proxies:
  - name: ll-1
    type: anytls
    server: 203.0.113.10
    port: 8443
    password: secret
    sni: tls.example.com
    skip-cert-verify: true
`
	ps, err := ParseSubscription(yaml)
	if err != nil {
		t.Fatalf("parse clash: %v", err)
	}
	if len(ps) != 1 || ps[0].Type != "anytls" {
		t.Fatalf("unexpected proxies: %#v", ps)
	}
	if ps[0].Password != "secret" || !ps[0].SkipCertVerify {
		t.Fatalf("fields mismatch: %#v", ps[0])
	}
}

func TestParseVLESSWSURI(t *testing.T) {
	p, err := parseURI("vless://11111111-2222-3333-4444-555555555555@example.com:443?type=ws&security=tls&host=ws.example.com&path=%2Fws&sni=tls.example.com#ws-node")
	if err != nil {
		t.Fatalf("parse vless ws: %v", err)
	}
	if p.Type != ProxyVLESS || p.Transport != "ws" {
		t.Fatalf("transport mismatch: %#v", p)
	}
	if p.WSPath != "/ws" || p.WSHost != "ws.example.com" || p.Sni != "tls.example.com" {
		t.Fatalf("ws fields mismatch: %#v", p)
	}
}

func TestParseVLESSRealityURI(t *testing.T) {
	uri := "vless://11111111-2222-3333-4444-555555555555@example.com:443?encryption=none&security=reality&sni=updates.example.com&fp=ios&flow=xtls-rprx-vision&pbk=jNXHt1yRo0vDuchQlIP6Z0ZvjT3KtzVI-T4E7RoLJS0&sid=2edcfbb7#reality-node"
	p, err := parseURI(uri)
	if err != nil {
		t.Fatalf("parse vless reality: %v", err)
	}
	if p.Cipher != "reality" || p.Flow != "xtls-rprx-vision" {
		t.Fatalf("security/flow mismatch: %#v", p)
	}
	if p.Sni != "updates.example.com" || p.Fingerprint != "ios" {
		t.Fatalf("sni/fp mismatch: %#v", p)
	}
	if p.RealityOpts["public-key"] == "" || p.RealityOpts["short-id"] != "2edcfbb7" {
		t.Fatalf("reality opts mismatch: %#v", p.RealityOpts)
	}
}

func TestFilterPseudoNodes(t *testing.T) {
	yaml := `
proxies:
  - {name: "剩余流量：74 GB", type: ss, server: 203.0.113.1, port: 443, cipher: aes-128-gcm, password: x}
  - {name: "套餐到期：2027-04-09", type: ss, server: 203.0.113.2, port: 443, cipher: aes-128-gcm, password: x}
  - {name: "hk-01", type: ss, server: 203.0.113.3, port: 443, cipher: aes-128-gcm, password: x}
`
	ps, err := ParseSubscription(yaml)
	if err != nil {
		t.Fatalf("parse clash: %v", err)
	}
	if len(ps) != 1 || ps[0].Name != "hk-01" {
		t.Fatalf("pseudo nodes not filtered: %#v", ps)
	}
}

func TestParseClashVLESSWSOpts(t *testing.T) {
	yaml := `
proxies:
  - name: ws-1
    type: vless
    server: example.com
    port: 443
    uuid: 11111111-2222-3333-4444-555555555555
    network: ws
    tls: true
    servername: tls.example.com
    ws-opts:
      path: /pq/sg1
      headers:
        Host: ws.example.com
`
	ps, err := ParseSubscription(yaml)
	if err != nil {
		t.Fatalf("parse clash vless: %v", err)
	}
	if len(ps) != 1 {
		t.Fatalf("unexpected proxies: %#v", ps)
	}
	p := ps[0]
	if p.Transport != "ws" || p.WSPath != "/pq/sg1" || p.WSHost != "ws.example.com" {
		t.Fatalf("ws opts not normalized: %#v", p)
	}
}
