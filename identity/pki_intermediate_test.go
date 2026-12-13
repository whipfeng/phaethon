package identity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"testing"
	"time"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T, cn string, parent *testCA, eku []x509.ExtKeyUsage, maxPathLen int) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		MaxPathLen:            maxPathLen,
		MaxPathLenZero:        maxPathLen == 0,
		ExtKeyUsage:           eku,
	}
	parentCert, parentKey := tmpl, key
	if parent != nil {
		parentCert, parentKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parentCert, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// newTestLeaf 由 parent 签发一张 CN=nodeID 的节点证书，返回证书链 PEM 与私钥 PEM。
func newTestLeaf(t *testing.T, parent *testCA, nodeID string) (certChainPEM, keyPEM []byte, leaf *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: nodeID},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent.cert, &key.PublicKey, parent.key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err = x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certChainPEM = append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), parent.pem...)
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certChainPEM, keyPEM, leaf
}

func TestParseLeafSignedByIntermediate(t *testing.T) {
	root := newTestCA(t, "root", nil, nil, 1)
	issuing := newTestCA(t, "node-issuing", root,
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, 0)
	certChain, keyPEM, _ := newTestLeaf(t, issuing, "node1")

	id, err := Parse(certChain, keyPEM, root.pem)
	if err != nil {
		t.Fatalf("Parse with intermediate chain failed: %v", err)
	}
	if id.NodeID != "node1" {
		t.Fatalf("NodeID=%q want node1", id.NodeID)
	}
}

func TestParseRejectsMissingIntermediate(t *testing.T) {
	root := newTestCA(t, "root", nil, nil, 1)
	issuing := newTestCA(t, "node-issuing", root,
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, 0)
	certChain, keyPEM, _ := newTestLeaf(t, issuing, "node1")

	leafOnly := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certChainBlock(t, certChain)})
	if _, err := Parse(leafOnly, keyPEM, root.pem); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Parse without intermediate: err=%v want ErrInvalid", err)
	}
}

func certChainBlock(t *testing.T, chainPEM []byte) []byte {
	t.Helper()
	block, _ := pem.Decode(chainPEM)
	if block == nil {
		t.Fatal("decode chain")
	}
	return block.Bytes
}

func TestMessageSigningRoleIsolation(t *testing.T) {
	root := newTestCA(t, "root", nil, nil, 1)
	issuing := newTestCA(t, "node-issuing", root,
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, 0)
	message := newTestCA(t, "message-signing", root, []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}, 0)

	r := &RosterLSA{Epoch: 1, Entries: []RosterEntry{{NodeID: "node1", Fingerprint: "aa"}}}
	if err := SignRoster(message.key, r); err != nil {
		t.Fatal(err)
	}
	if err := VerifyRoster(r, message.cert); err != nil {
		t.Fatalf("message-signing roster should verify: %v", err)
	}
	if err := VerifyRoster(r, issuing.cert); !errors.Is(err, ErrRosterSig) {
		t.Fatalf("node-issuing must not verify roster: err=%v", err)
	}

	p := &PolicyLSA{Epoch: 1, Entries: []PolicyEntry{{NodeID: "node1", Subnet: "198.51.100.0/24"}}}
	if err := SignPolicy(message.key, p); err != nil {
		t.Fatal(err)
	}
	if err := VerifyPolicy(p, message.cert); err != nil {
		t.Fatalf("message-signing policy should verify: %v", err)
	}
	if err := VerifyPolicy(p, issuing.cert); !errors.Is(err, ErrPolicySig) {
		t.Fatalf("node-issuing must not verify policy: err=%v", err)
	}
}
