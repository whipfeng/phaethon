package server

import (
	"crypto/tls"
	"net"
	"testing"

	"phaethon/config"
)

func TestNormalizeSNI(t *testing.T) {
	cases := map[string]string{
		"":                   "",
		"Example.COM":        "example.com",
		"example.com.":       "example.com",
		"  example.com  ":    "example.com",
		"www.example.com.": "www.example.com",
	}
	for in, want := range cases {
		if got := normalizeSNI(in); got != want {
			t.Errorf("normalizeSNI(%q) = %q, want %q", in, got, want)
		}
	}
}

func dialTrojanSNI(ln net.Listener, sni string) (*tls.Conn, error) {
	return tls.Dial("tcp", ln.Addr().String(), &tls.Config{
		ServerName:         sni,
		InsecureSkipVerify: true,
	})
}

// Unknown SNI may only fall back to the mapping with an empty Sni.
func TestTrojanSNIFallbackToDefaultOnly(t *testing.T) {
	ln, err := StartTrojanSNI([]*config.Mapping{
		{Name: "sni", Sni: "www.example.com", Password: "a"},
		{Name: "default", Password: "b"},
	}, 0)
	if err != nil {
		t.Fatalf("StartTrojanSNI: %v", err)
	}
	defer ln.Close()

	// Case and trailing dot are insignificant.
	if conn, err := dialTrojanSNI(ln, "WWW.example.com."); err != nil {
		t.Fatalf("normalized SNI should match: %v", err)
	} else {
		conn.Close()
	}
	if conn, err := dialTrojanSNI(ln, ""); err != nil {
		t.Fatalf("empty SNI should use default mapping: %v", err)
	} else {
		conn.Close()
	}
	if conn, err := dialTrojanSNI(ln, "other.example"); err != nil {
		t.Fatalf("unknown SNI should use default mapping: %v", err)
	} else {
		conn.Close()
	}
}

// A sole mapping with a non-empty Sni answers only for that exact SNI; it is
// not an implicit fallback for SNI-less or unknown clients. Its certificate
// still carries the SNI as SAN.
func TestTrojanSNISoleMappingRequiresSNI(t *testing.T) {
	ln, err := StartTrojanSNI([]*config.Mapping{
		{Name: "solo", Sni: "www.example.com", Password: "a"},
	}, 0)
	if err != nil {
		t.Fatalf("StartTrojanSNI: %v", err)
	}
	defer ln.Close()

	conn, err := dialTrojanSNI(ln, "www.example.com")
	if err != nil {
		t.Fatalf("matching SNI should reach the sole mapping: %v", err)
	}
	leaf := conn.ConnectionState().PeerCertificates[0]
	if err := leaf.VerifyHostname("www.example.com"); err != nil {
		t.Fatalf("cert must carry SNI as SAN: %v", err)
	}
	if leaf.Subject.CommonName != "www.example.com" {
		t.Fatalf("CN = %q, want www.example.com", leaf.Subject.CommonName)
	}
	conn.Close()

	for _, sni := range []string{"", "other.example"} {
		if conn, err := dialTrojanSNI(ln, sni); err == nil {
			conn.Close()
			t.Fatalf("sni=%q must not fall back to a sole non-empty SNI mapping", sni)
		}
	}
}

// Without an empty-Sni mapping and with several SNI mappings, an unmatched
// SNI must fail the handshake instead of silently routing to a wrong password.
func TestTrojanSNIRejectsUnknownWithoutDefault(t *testing.T) {
	ln, err := StartTrojanSNI([]*config.Mapping{
		{Name: "a", Sni: "a.example", Password: "a"},
		{Name: "b", Sni: "b.example", Password: "b"},
	}, 0)
	if err != nil {
		t.Fatalf("StartTrojanSNI: %v", err)
	}
	defer ln.Close()

	if conn, err := dialTrojanSNI(ln, "A.EXAMPLE."); err != nil {
		t.Fatalf("normalized SNI should match: %v", err)
	} else {
		conn.Close()
	}
	if conn, err := dialTrojanSNI(ln, "c.example"); err == nil {
		conn.Close()
		t.Fatal("expected handshake failure for unknown SNI without default mapping")
	}
}
