package e2e

import (
	"errors"
	"testing"
)

func TestNegotiate(t *testing.T) {
	n, err := negotiate(DefaultCapabilities(), DefaultCapabilities())
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	if n.AEAD != AEADAESGCM || n.Version != Version || n.Flags != DefaultCapabilities().Flags {
		t.Fatalf("unexpected default: %+v", n)
	}

	local := Capabilities{
		Version:    Version,
		AEADs:      []uint8{AEADChaCha20Poly1305},
		Flags:      CapFragmentation | CapFlowID,
		MaxPayload: 1200,
	}
	peer := Capabilities{
		Version:    Version,
		AEADs:      []uint8{AEADAESGCM, AEADChaCha20Poly1305},
		Flags:      CapFlowID | CapControl,
		MaxPayload: 1400,
	}
	n, err = negotiate(local, peer)
	if err != nil {
		t.Fatalf("intersection: %v", err)
	}
	if n.AEAD != AEADChaCha20Poly1305 || n.Flags != CapFlowID || n.MaxPayload != 1200 {
		t.Fatalf("intersection mismatch: %+v", n)
	}

	if _, err := negotiate(Capabilities{Version: Version, AEADs: []uint8{AEADAESGCM}}, Capabilities{Version: 2, AEADs: []uint8{AEADAESGCM}}); !errors.Is(err, ErrVersionMismatch) {
		t.Fatalf("version: %v", err)
	}
	if _, err := negotiate(Capabilities{Version: Version, AEADs: []uint8{AEADAESGCM}}, Capabilities{Version: Version, AEADs: []uint8{AEADChaCha20Poly1305}}); !errors.Is(err, ErrNoCommonAEAD) {
		t.Fatalf("aead: %v", err)
	}
}

func TestSessionCapabilityNegotiation(t *testing.T) {
	caKey, ca := newCA(t)
	certA := issueCert(t, caKey, ca, "nodeA")
	certB := issueCert(t, caKey, ca, "nodeB")
	pool := x509Pool(ca)

	p := runPair(t,
		HandshakeConfig{Certificate: certA, RootCAs: pool, ExpectedPeer: "nodeB", AEADs: []uint8{AEADAESGCM}},
		HandshakeConfig{Certificate: certB, RootCAs: pool, ExpectedPeer: "nodeA", AEADs: []uint8{AEADChaCha20Poly1305, AEADAESGCM}},
	)
	if p.cerr != nil || p.serr != nil {
		t.Fatalf("handshake failed: client=%v server=%v", p.cerr, p.serr)
	}
	if p.client.AEADAlg != AEADAESGCM || p.server.AEADAlg != AEADAESGCM {
		t.Fatalf("negotiated AEAD mismatch: %d %d", p.client.AEADAlg, p.server.AEADAlg)
	}
	if p.client.Caps != p.server.Caps {
		t.Fatalf("caps mismatch: %+v vs %+v", p.client.Caps, p.server.Caps)
	}
}

func TestSessionNoCommonAEAD(t *testing.T) {
	caKey, ca := newCA(t)
	certA := issueCert(t, caKey, ca, "nodeA")
	certB := issueCert(t, caKey, ca, "nodeB")
	pool := x509Pool(ca)

	p := runPair(t,
		HandshakeConfig{Certificate: certA, RootCAs: pool, ExpectedPeer: "nodeB", AEADs: []uint8{AEADAESGCM}},
		HandshakeConfig{Certificate: certB, RootCAs: pool, ExpectedPeer: "nodeA", AEADs: []uint8{AEADChaCha20Poly1305}},
	)
	if p.cerr == nil || p.serr == nil {
		t.Fatalf("expected both sides to fail: client=%v server=%v", p.cerr, p.serr)
	}
}
