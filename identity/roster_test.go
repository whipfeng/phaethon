package identity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"testing"
	"time"
)

func rosterTestCA(t *testing.T) (*ecdsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "phaethon-mesh-ca"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create ca: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse ca: %v", err)
	}
	return key, cert
}

// TestRosterSignVerifyRoundTrip：签名/验签往返 + 条目顺序无关（Canonical 排序）。
func TestRosterSignVerifyRoundTrip(t *testing.T) {
	caKey, caCert := rosterTestCA(t)
	r := RosterLSA{
		Epoch:   7,
		Entries: []RosterEntry{{NodeID: "qg", Fingerprint: "22"}, {NodeID: "mb", Fingerprint: "11"}},
	}
	if err := SignRoster(caKey, &r); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if len(r.CAsig) == 0 {
		t.Fatal("signature missing")
	}
	if err := VerifyRoster(&r, caCert); err != nil {
		t.Fatalf("verify: %v", err)
	}

	// 条目顺序打乱后验签仍通过（签名对排序后的规范字节负责）。
	r.Entries[0], r.Entries[1] = r.Entries[1], r.Entries[0]
	if err := VerifyRoster(&r, caCert); err != nil {
		t.Fatalf("verify after reorder: %v", err)
	}
}

// TestRosterVerifyRejectsTamper：篡改条目/epoch/签名/CA 都必须拒绝。
func TestRosterVerifyRejectsTamper(t *testing.T) {
	caKey, caCert := rosterTestCA(t)
	r := RosterLSA{
		Epoch:   7,
		Entries: []RosterEntry{{NodeID: "qg", Fingerprint: "22"}},
	}
	if err := SignRoster(caKey, &r); err != nil {
		t.Fatalf("sign: %v", err)
	}

	// 篡改条目。
	r2 := r
	r2.Entries = append(r2.Entries, RosterEntry{NodeID: "attacker", Fingerprint: "ff"})
	if err := VerifyRoster(&r2, caCert); err == nil {
		t.Fatal("tampered entries must fail")
	}

	// 篡改 epoch（重放旧名单换号）。
	r3 := r
	r3.Epoch = 6
	if err := VerifyRoster(&r3, caCert); err == nil {
		t.Fatal("tampered epoch must fail")
	}

	// 另一个 CA 验签 → 拒绝。
	otherKey, otherCert := rosterTestCA(t)
	_ = otherKey
	if err := VerifyRoster(&r, otherCert); err == nil {
		t.Fatal("wrong CA must fail")
	}

	// 缺签名。
	unsigned := RosterLSA{Epoch: 7, Entries: r.Entries}
	if err := VerifyRoster(&unsigned, caCert); err == nil {
		t.Fatal("missing signature must fail")
	}
}

// TestVerifyRosterMultipleCAs：ca.crt 同时包含新旧 CA 时，任一 CA 签发的
// roster 都应通过验签；只保留旧 CA 时新 CA 签的名单仍必须被拒。
func TestVerifyRosterMultipleCAs(t *testing.T) {
	_, der1 := genCA(t)
	key2, der2 := genCA(t)
	ca1, err := x509.ParseCertificate(der1)
	if err != nil {
		t.Fatalf("parse ca1: %v", err)
	}
	ca2, err := x509.ParseCertificate(der2)
	if err != nil {
		t.Fatalf("parse ca2: %v", err)
	}
	r := RosterLSA{Epoch: 7, Entries: []RosterEntry{{NodeID: "nodeX", Fingerprint: "aa"}}}
	if err := SignRoster(key2, &r); err != nil {
		t.Fatalf("sign: %v", err)
	}
	if err := VerifyRoster(&r, ca1, ca2); err != nil {
		t.Fatalf("multi-CA verify: %v", err)
	}
	if err := VerifyRoster(&r, ca2); err != nil {
		t.Fatalf("new CA alone: %v", err)
	}
	if err := VerifyRoster(&r, ca1); err == nil {
		t.Fatal("old CA alone must reject a new-CA-signed roster")
	}
}

// TestCanonicalRosterBytesStable：规范字节确定性（排序 + epoch BE 编码）。
func TestCanonicalRosterBytesStable(t *testing.T) {
	a := RosterLSA{Epoch: 9, Entries: []RosterEntry{{NodeID: "b", Fingerprint: "2"}, {NodeID: "a", Fingerprint: "1"}}}
	b := RosterLSA{Epoch: 9, Entries: []RosterEntry{{NodeID: "a", Fingerprint: "1"}, {NodeID: "b", Fingerprint: "2"}}}
	if string(CanonicalRosterBytes(&a)) != string(CanonicalRosterBytes(&b)) {
		t.Fatal("canonical bytes must be order-independent")
	}
	c := a
	c.Epoch = 10
	if string(CanonicalRosterBytes(&a)) == string(CanonicalRosterBytes(&c)) {
		t.Fatal("epoch must affect canonical bytes")
	}
}
