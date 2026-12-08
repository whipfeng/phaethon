package server

import (
	"crypto/tls"
	"testing"

	"phaethon/config"
)

// TestTrojanOuterListenerDoesNotRequireClientCert guarantees the per-link P2P
// identity work did not leak into the ordinary Trojan listener: a normal TLS
// client without a client certificate must still complete the outer handshake.
// (The inner mTLS only runs inside the BIND/PORT=2 P2P channel.)
func TestTrojanOuterListenerDoesNotRequireClientCert(t *testing.T) {
	ln, err := StartTrojanSNI([]*config.Mapping{{Name: "trojan", Password: "pw"}}, 0)
	if err != nil {
		t.Fatalf("StartTrojanSNI: %v", err)
	}
	defer ln.Close()

	conn, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("outer Trojan listener rejected a certificate-less client: %v", err)
	}
	conn.Close()
}
