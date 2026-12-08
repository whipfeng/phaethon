package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"testing"
	"time"

	"phaethon/config"
	"phaethon/dialer"
	"phaethon/frame"
	"phaethon/identity"
	"phaethon/mesh"
	"phaethon/p2p"
)

// genP2PTestIdentity builds a CA + dual-use node certificate and returns a
// parsed Identity (CN = nodeID).
func genP2PTestIdentity(t *testing.T, nodeID string) *identity.Identity {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ca key: %v", err)
	}
	caTpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "p2p-test-ca"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create ca: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca: %v", err)
	}
	nodeKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen node key: %v", err)
	}
	nodeTpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: nodeID},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	nodeDER, err := x509.CreateCertificate(rand.Reader, nodeTpl, caCert, &nodeKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("issue node cert: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: nodeDER})
	keyDER, err := x509.MarshalPKCS8PrivateKey(nodeKey)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	id, err := identity.Parse(certPEM, keyPEM, caPEM)
	if err != nil {
		t.Fatalf("identity.Parse: %v", err)
	}
	return id
}

// TestHTunnelP2P_MTLS_E2E runs a full loopback with the passive mapping and the
// active proxy both REQUIRED: the WebSocket mesh carrier must complete the inner
// node-identity mTLS handshake before the P2P session registers.
func TestHTunnelP2P_MTLS_E2E(t *testing.T) {
	const nodeID = "p2p-node"
	id := genP2PTestIdentity(t, nodeID)
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	handler := &meshTestHandler{
		regCh:   make(chan string, 4),
		meshGot: make(chan []byte, 4),
	}
	mgr := p2p.NewP2PManager("srv-node", "test", nil)
	mgr.SetMeshHandler(handler)

	oldMgr := p2p.GlobalP2PManager
	p2p.GlobalP2PManager = mgr
	t.Cleanup(func() { p2p.GlobalP2PManager = oldMgr })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srv := &HTunnelServer{
		BaseServer: BaseServer{
			// Required passive policy: plaintext must be rejected.
			Mapping: &config.Mapping{Name: "ht-mtls-test", Port: port},
		},
		Password: "testpw",
	}
	httpSrv := &http.Server{Handler: srv}
	go func() { _ = httpSrv.Serve(ln) }()
	defer httpSrv.Close()

	d := &dialer.HTunnelDialer{BaseDialer: dialer.BaseDialer{Proxy: &config.Proxy{
		Name:     "test-ht",
		Type:     "h_tunnel",
		URL:      fmt.Sprintf("http://127.0.0.1:%d/", port),
		Password: "testpw",
		// Required active policy (zero value).
	}}}

	tr, err := d.DialP2P()
	if err != nil {
		t.Fatalf("DialP2P (required mTLS): %v", err)
	}
	defer tr.Close()

	if c, ok := tr.(interface{ PeerCN() string }); !ok || c.PeerCN() != nodeID {
		t.Fatalf("transport PeerCN = %v, want %q", tr, nodeID)
	}

	hello := mesh.GossipInfo{
		Cmd:             "gossip",
		ProtocolVersion: p2p.P2PProtocolVersion,
		Seq:             1,
		ClaimedSubnets: []mesh.GossipClaimedSubnet{
			{Subnet: "100.82.0.0/16", NodeID: nodeID, Hop: 0},
		},
	}
	helloData, _ := json.Marshal(hello)
	if err := tr.Send(frame.FrameGossip, helloData, true); err != nil {
		t.Fatalf("send gossip: %v", err)
	}

	select {
	case got := <-handler.regCh:
		if got != nodeID {
			t.Fatalf("registered nodeID = %q, want %q (CN-bound)", got, nodeID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("passive side did not register the mTLS-authenticated peer")
	}
}

// TestHTunnelP2P_MTLSRequiredRejectsPlaintext: required passive policy with no
// inner TLS must fail closed even though the carrier (h_tunnel) itself works.
func TestHTunnelP2P_MTLSRequiredRejectsPlaintext(t *testing.T) {
	// No local identity and required node policy: both sides required.
	identity.SetCurrent(nil)
	t.Cleanup(func() { identity.SetCurrent(nil) })
	oldDefault := config.P2PIdentityOptionalDefault()
	config.SetP2PIdentityOptionalDefault(false)
	t.Cleanup(func() { config.SetP2PIdentityOptionalDefault(oldDefault) })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srv := &HTunnelServer{
		BaseServer: BaseServer{
			Mapping: &config.Mapping{Name: "ht-mtls-required", Port: port},
		},
		Password: "testpw",
	}
	httpSrv := &http.Server{Handler: srv}
	go func() { _ = httpSrv.Serve(ln) }()
	defer httpSrv.Close()

	d := &dialer.HTunnelDialer{BaseDialer: dialer.BaseDialer{Proxy: &config.Proxy{
		Name:     "test-ht",
		Type:     "h_tunnel",
		URL:      fmt.Sprintf("http://127.0.0.1:%d/", port),
		Password: "testpw",
	}}}

	if _, err := d.DialP2P(); err == nil {
		t.Fatal("DialP2P succeeded with required identity and no identity/ deployed")
	}
}
