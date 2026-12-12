package server

import (
	"bytes"
	"crypto/tls"
	"testing"

	"phaethon/config"
	"phaethon/identity"
	"phaethon/util"
)

// TestTrojanSNIUsesIdentityCertificate: with identity/ deployed, the Trojan
// listener must serve the mesh CA-issued node certificate instead of minting a
// per-SNI self-signed one. Clients still dial with skip-cert-verify until the
// identity cert gains SANs; the inner P2P mTLS remains the authenticity check.
func TestTrojanSNIUsesIdentityCertificate(t *testing.T) {
	cert, err := util.GenerateSelfSignedCert()
	if err != nil {
		t.Fatalf("generate identity cert: %v", err)
	}
	identity.SetCurrent(&identity.Identity{Certificate: cert})
	defer identity.SetCurrent(nil)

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
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	peer := conn.ConnectionState().PeerCertificates[0]
	if !bytes.Equal(peer.Raw, cert.Certificate[0]) {
		t.Fatal("trojan listener served a generated cert instead of the identity cert")
	}
}
