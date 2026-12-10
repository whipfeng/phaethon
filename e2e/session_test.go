package e2e

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"testing"
	"time"
)

type testPair struct {
	client *Session
	server *Session
	cerr   error
	serr   error
}

func runPair(t *testing.T, clientCfg, serverCfg HandshakeConfig) testPair {
	t.Helper()
	// Real TCP loopback: net.Pipe is synchronous and can deadlock when TLS
	// writes an alert while the peer is writing its own handshake flight.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	type srvRes struct {
		s    *Session
		conn net.Conn
		err  error
	}
	ch := make(chan srvRes, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			ch <- srvRes{err: err}
			return
		}
		s, err := Accept(conn, serverCfg)
		if err != nil {
			_ = conn.Close()
		}
		ch <- srvRes{s: s, conn: conn, err: err}
	}()

	cliConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cliConn.Close() })

	client, cerr := Dial(cliConn, clientCfg)
	sr := <-ch
	if sr.conn != nil {
		t.Cleanup(func() { sr.conn.Close() })
	}
	return testPair{client: client, server: sr.s, cerr: cerr, serr: sr.err}
}

func newCA(t *testing.T) (*ecdsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-mesh-ca"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return key, cert
}

func issueCert(t *testing.T, caKey *ecdsa.PrivateKey, ca *x509.Certificate, cn string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

func certFingerprint(c tls.Certificate) string {
	return fmt.Sprintf("%x", sha256.Sum256(c.Certificate[0]))
}

func x509Pool(ca *x509.Certificate) *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca)
	return p
}

func TestSessionHandshakeSealOpen(t *testing.T) {
	caKey, ca := newCA(t)
	certA := issueCert(t, caKey, ca, "nodeA")
	certB := issueCert(t, caKey, ca, "nodeB")
	pool := x509.NewCertPool()
	pool.AddCert(ca)

	roster := map[string]string{"nodeA": certFingerprint(certA), "nodeB": certFingerprint(certB)}
	verify := func(cn, fp string) bool { return roster[cn] == fp }

	clientCfg := HandshakeConfig{
		Certificate:  certA,
		RootCAs:      pool,
		ExpectedPeer: "nodeB",
		VerifyPeer:   verify,
	}
	serverCfg := HandshakeConfig{
		Certificate:  certB,
		RootCAs:      pool,
		ExpectedPeer: "nodeA",
		VerifyPeer:   verify,
	}

	p := runPair(t, clientCfg, serverCfg)
	if p.cerr != nil || p.serr != nil {
		t.Fatalf("handshake failed: client=%v server=%v", p.cerr, p.serr)
	}
	if p.client.PeerNodeID != "nodeB" || p.server.PeerNodeID != "nodeA" {
		t.Fatalf("peer ids: %q %q", p.client.PeerNodeID, p.server.PeerNodeID)
	}
	if p.client.SessionID != p.server.SessionID || p.client.SessionID == 0 {
		t.Fatalf("session id mismatch: %d %d", p.client.SessionID, p.server.SessionID)
	}
	if p.client.SessionIndex != p.server.SessionIndex || p.client.SessionIndex == 0 {
		t.Fatalf("session index mismatch: %d %d", p.client.SessionIndex, p.server.SessionIndex)
	}

	pkt, err := p.client.Seal(42, []byte("complete original IP packet"))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	h, pt, err := p.server.Open(pkt)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if h.SessionIndex != p.client.SessionIndex || h.FlowID != 42 || string(pt) != "complete original IP packet" {
		t.Fatalf("open mismatch: %+v %q", h, pt)
	}
	if _, _, err := p.server.Open(pkt); !errors.Is(err, ErrReplay) {
		t.Fatalf("replay: %v", err)
	}

	// Reverse direction uses the opposite key.
	rpkt, err := p.server.Seal(43, []byte("reply"))
	if err != nil {
		t.Fatalf("server seal: %v", err)
	}
	if _, rpt, err := p.client.Open(rpkt); err != nil || string(rpt) != "reply" {
		t.Fatalf("client open: %v %q", err, rpt)
	}

	// A side must not be able to open its own outbound packet.
	if _, _, err := p.client.Open(pkt); !errors.Is(err, ErrOpenFailed) {
		t.Fatalf("directionality: %v", err)
	}
}

func TestHandshakeRecoverFlag(t *testing.T) {
	caKey, ca := newCA(t)
	certA := issueCert(t, caKey, ca, "nodeA")
	certB := issueCert(t, caKey, ca, "nodeB")
	pool := x509.NewCertPool()
	pool.AddCert(ca)

	p := runPair(t,
		HandshakeConfig{Certificate: certA, RootCAs: pool, ExpectedPeer: "nodeB", Recover: true},
		HandshakeConfig{Certificate: certB, RootCAs: pool, ExpectedPeer: "nodeA"},
	)
	if p.cerr != nil || p.serr != nil {
		t.Fatalf("handshake failed: client=%v server=%v", p.cerr, p.serr)
	}
	if !p.server.PeerRecovered {
		t.Fatal("passive side must see the initiator's recovery request")
	}
	if p.client.PeerRecovered {
		t.Fatal("initiator must not see its own recovery request as a peer request")
	}
}

func TestSessionRejectsExpectedPeerMismatch(t *testing.T) {
	caKey, ca := newCA(t)
	certA := issueCert(t, caKey, ca, "nodeA")
	certB := issueCert(t, caKey, ca, "nodeB")
	pool := x509.NewCertPool()
	pool.AddCert(ca)

	p := runPair(t,
		HandshakeConfig{Certificate: certA, RootCAs: pool, ExpectedPeer: "nodeC"},
		HandshakeConfig{Certificate: certB, RootCAs: pool, ExpectedPeer: "nodeA"},
	)
	if p.cerr == nil {
		t.Fatal("client accepted unexpected server")
	}
	if p.serr == nil {
		t.Fatal("server should fail when the client aborts")
	}
}

func TestSessionRejectsRosterMismatch(t *testing.T) {
	caKey, ca := newCA(t)
	certA := issueCert(t, caKey, ca, "nodeA")
	certB := issueCert(t, caKey, ca, "nodeB")
	pool := x509.NewCertPool()
	pool.AddCert(ca)

	p := runPair(t,
		HandshakeConfig{Certificate: certA, RootCAs: pool, VerifyPeer: func(string, string) bool { return true }},
		HandshakeConfig{Certificate: certB, RootCAs: pool, VerifyPeer: func(string, string) bool { return false }},
	)
	if p.cerr == nil || p.serr == nil {
		t.Fatalf("expected both sides to fail: client=%v server=%v", p.cerr, p.serr)
	}
}
