package config

import "testing"

func boolPtr(v bool) *bool { return &v }

func intPtr(v int) *int { return &v }

func TestIsP2P_HTunnelCanBeDisabled(t *testing.T) {
	p := &Proxy{Type: "H_TUNNEL", P2P: boolPtr(false)}
	if p.IsP2P() {
		t.Fatal("h_tunnel with p2p=false must report disabled")
	}
	if (&Proxy{Type: "H_TUNNEL"}).IsP2P() {
		t.Fatal("h_tunnel without an explicit flag defaults to disabled")
	}
	if !(&Proxy{Type: "H_TUNNEL", P2P: boolPtr(true)}).IsP2P() {
		t.Fatal("h_tunnel with p2p=true must report enabled")
	}
}

func TestIsP2P_RespectsExplicitFlagForOtherTypes(t *testing.T) {
	if (&Proxy{Type: "TROJAN", P2P: boolPtr(false)}).IsP2P() {
		t.Fatal("trojan with p2p=false must report disabled")
	}
	if (&Proxy{Type: "TROJAN"}).IsP2P() {
		t.Fatal("trojan without an explicit flag defaults to disabled")
	}
	if !(&Proxy{Type: "TROJAN", P2P: boolPtr(true)}).IsP2P() {
		t.Fatal("trojan with p2p=true must report enabled")
	}
}

func TestPathMTUValue(t *testing.T) {
	cases := []struct {
		in   *int
		want int
	}{
		{nil, 0}, {intPtr(0), 0}, {intPtr(575), 0}, {intPtr(576), 576},
		{intPtr(1280), 1280}, {intPtr(1288), 1288}, {intPtr(1491), 1491},
		{intPtr(1492), 1492}, {intPtr(1500), 1500}, {intPtr(1501), 0},
	}
	for _, c := range cases {
		p := &Proxy{PathMTU: c.in}
		if got := p.PathMTUValue(); got != c.want {
			t.Fatalf("PathMTUValue(%v) = %d, want %d", c.in, got, c.want)
		}
	}
	if got := (*Proxy)(nil).PathMTUValue(); got != 0 {
		t.Fatalf("nil proxy PathMTUValue = %d, want 0", got)
	}
}

func TestSameP2PSession_IgnoresRuntimeOnlyFields(t *testing.T) {
	a := &Proxy{Name: "p", Type: "TROJAN", Server: "1.2.3.4", Port: 443, Password: "x"}
	b := &Proxy{Name: "p", Type: "TROJAN", Server: "1.2.3.4", Port: 443, Password: "x"}
	b.Next = &Proxy{Name: "next", Type: "SOCKS5"}
	b.UpRateLimiter = NewRateLimiter("up", 1024)
	b.DownRateLimiter = NewRateLimiter("down", 1024)
	if !a.SameP2PSession(b) {
		t.Fatal("runtime-only fields must not force a session restart")
	}
}

func TestSameP2PSession_DetectsConfigChange(t *testing.T) {
	a := &Proxy{Name: "p", Type: "TROJAN", Server: "1.2.3.4", Port: 443, Password: "x"}
	b := &Proxy{Name: "p", Type: "TROJAN", Server: "1.2.3.4", Port: 443, Password: "y"}
	if a.SameP2PSession(b) {
		t.Fatal("password change must be detected")
	}
	b.Password = "x"
	b.P2PUDP = boolPtr(true)
	if a.SameP2PSession(b) {
		t.Fatal("p2p-udp change must be detected")
	}
}
