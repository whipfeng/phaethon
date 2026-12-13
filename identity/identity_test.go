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
	"os"
	"path/filepath"
	"testing"
	"time"
)

// genCA 生成自签 CA（测试用，ECDSA P-256 快速）。
func genCA(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ca key: %v", err)
	}
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "mesh-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create ca: %v", err)
	}
	return key, der
}

// issueNode 用 CA 签发一张节点证书（CN 可指定，有效期可控制，EKU 双用）。
func issueNode(t *testing.T, caKey *ecdsa.PrivateKey, caDER []byte, cn string, notBefore, notAfter time.Time) (certPEM, keyPEM []byte) {
	t.Helper()
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca: %v", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen node key: %v", err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("issue node cert: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

func pemCA(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// writeIdentity 把三文件写入临时目录。
func writeIdentity(t *testing.T, certPEM, keyPEM, caPEM []byte) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string][]byte{"node.crt": certPEM, "node.key": keyPEM, "ca.crt": caPEM}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

func TestLoadValidIdentity(t *testing.T) {
	caKey, caDER := genCA(t)
	certPEM, keyPEM := issueNode(t, caKey, caDER, "vm", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	dir := writeIdentity(t, certPEM, keyPEM, pemCA(caDER))

	id, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if id.NodeID != "vm" {
		t.Fatalf("NodeID = %q, want vm", id.NodeID)
	}
	if id.Leaf == nil || id.Leaf.Subject.CommonName != "vm" {
		t.Fatalf("leaf missing or wrong CN")
	}
	if id.CACertPool == nil {
		t.Fatal("ca pool nil")
	}
	// tls.Certificate 私钥必须可用（不为 nil 且类型正确）。
	if _, ok := id.Certificate.PrivateKey.(*ecdsa.PrivateKey); !ok {
		t.Fatalf("certificate private key type = %T", id.Certificate.PrivateKey)
	}
}

// TestRootCAsIncludesMeshCA：载体 TLS 的根池必须同时包含系统根与 mesh CA，
// 否则自建节点证书永远 unknown authority。
func TestRootCAsIncludesMeshCA(t *testing.T) {
	caKey, caDER := genCA(t)
	certPEM, keyPEM := issueNode(t, caKey, caDER, "vm", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	id, err := Parse(certPEM, keyPEM, pemCA(caDER))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	pool := id.RootCAs()
	if pool == nil {
		t.Fatal("RootCAs nil")
	}
	if _, err := id.Leaf.Verify(x509.VerifyOptions{Roots: pool}); err != nil {
		t.Fatalf("mesh CA missing from RootCAs: %v", err)
	}
}

// TestRootCAsIncludesAllMeshCAs：ca.crt 含新旧两张 CA 时，载体 TLS 的根池
// 必须两张都包含；节点证书由其中任一张签发都应能验链。
func TestRootCAsIncludesAllMeshCAs(t *testing.T) {
	key1, der1 := genCA(t)
	key2, der2 := genCA(t)
	certPEM, keyPEM := issueNode(t, key1, der1, "vm", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	caPEM := append(pemCA(der1), pemCA(der2)...)
	id, err := Parse(certPEM, keyPEM, caPEM)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(id.CACertificates) != 2 {
		t.Fatalf("CACertificates = %d, want 2", len(id.CACertificates))
	}
	otherPEM, _ := issueNode(t, key2, der2, "other", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	block, _ := pem.Decode(otherPEM)
	other, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse other cert: %v", err)
	}
	if _, err := other.Verify(x509.VerifyOptions{Roots: id.RootCAs()}); err != nil {
		t.Fatalf("second CA missing from RootCAs: %v", err)
	}
}

// TestLoadRosterCASeparatesMessageTrust：roster-ca.crt 存在时，证书链仍信任
// ca.crt 里的新旧 CA，但 roster/policy 验签只信 roster-ca.crt 的 CA。
func TestLoadRosterCASeparatesMessageTrust(t *testing.T) {
	key1, der1 := genCA(t)
	key2, der2 := genCA(t)
	certPEM, keyPEM := issueNode(t, key1, der1, "vm", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	dir := writeIdentity(t, certPEM, keyPEM, append(pemCA(der1), pemCA(der2)...))
	if err := os.WriteFile(filepath.Join(dir, "roster-ca.crt"), pemCA(der2), 0600); err != nil {
		t.Fatalf("write roster-ca.crt: %v", err)
	}
	id, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(id.CACertificates) != 2 {
		t.Fatalf("chain CAs = %d, want 2", len(id.CACertificates))
	}
	msgCAs := id.MessageTrustCAs()
	if len(msgCAs) != 1 {
		t.Fatalf("message CAs = %d, want 1", len(msgCAs))
	}
	ca2, err := x509.ParseCertificate(der2)
	if err != nil {
		t.Fatalf("parse ca2: %v", err)
	}
	if !msgCAs[0].Equal(ca2) {
		t.Fatal("message CA must be the new CA from roster-ca.crt")
	}

	// 旧 CA 签的 roster 在消息信任集合下必须被拒。
	oldRoster := RosterLSA{Epoch: 1, Entries: []RosterEntry{{NodeID: "vm", Fingerprint: "aa"}}}
	if err := SignRoster(key1, &oldRoster); err != nil {
		t.Fatalf("sign old roster: %v", err)
	}
	if err := VerifyRoster(&oldRoster, msgCAs...); err == nil {
		t.Fatal("old-CA-signed roster must be rejected by message trust")
	}
	// 新 CA 签的 roster 通过。
	newRoster := RosterLSA{Epoch: 2, Entries: []RosterEntry{{NodeID: "vm", Fingerprint: "bb"}}}
	if err := SignRoster(key2, &newRoster); err != nil {
		t.Fatalf("sign new roster: %v", err)
	}
	if err := VerifyRoster(&newRoster, msgCAs...); err != nil {
		t.Fatalf("new-CA-signed roster: %v", err)
	}

	// 证书链仍然信任旧 CA + 新 CA。
	otherPEM, _ := issueNode(t, key2, der2, "other", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	block, _ := pem.Decode(otherPEM)
	other, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse other cert: %v", err)
	}
	if _, err := other.Verify(x509.VerifyOptions{Roots: id.CACertPool}); err != nil {
		t.Fatalf("chain pool must trust both CAs: %v", err)
	}
}

func TestLoadMissingFiles(t *testing.T) {
	caKey, caDER := genCA(t)
	certPEM, keyPEM := issueNode(t, caKey, caDER, "vm", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))

	// 目录为空 → ErrNotDeployed。
	if _, err := Load(t.TempDir()); !errors.Is(err, ErrNotDeployed) {
		t.Fatalf("empty dir: err = %v, want ErrNotDeployed", err)
	}
	// 只缺一个文件 → ErrNotDeployed。
	dir := writeIdentity(t, certPEM, keyPEM, pemCA(caDER))
	if err := os.Remove(filepath.Join(dir, "node.key")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := Load(dir); !errors.Is(err, ErrNotDeployed) {
		t.Fatalf("missing node.key: err = %v, want ErrNotDeployed", err)
	}
}

func TestLoadInvalidCases(t *testing.T) {
	caKey, caDER := genCA(t)
	caPEM := pemCA(caDER)

	// 坏证书内容。
	dir := writeIdentity(t, []byte("not a pem"), []byte("not a pem"), caPEM)
	if _, err := Load(dir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("garbage files: err = %v, want ErrInvalid", err)
	}

	// CA 不匹配（另一个 CA 签的证书）。
	otherKey, otherDER := genCA(t)
	certPEM, keyPEM := issueNode(t, otherKey, otherDER, "vm", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	dir = writeIdentity(t, certPEM, keyPEM, caPEM)
	if _, err := Load(dir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong CA: err = %v, want ErrInvalid", err)
	}

	// 私钥与证书不配对。
	certPEM1, _ := issueNode(t, caKey, caDER, "vm", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	_, keyPEM2 := issueNode(t, caKey, caDER, "vm", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	dir = writeIdentity(t, certPEM1, keyPEM2, caPEM)
	if _, err := Load(dir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("key mismatch: err = %v, want ErrInvalid", err)
	}

	// CN 为空 / CN 非法。
	emptyCN, emptyKey := issueNode(t, caKey, caDER, "", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	dir = writeIdentity(t, emptyCN, emptyKey, caPEM)
	if _, err := Load(dir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty CN: err = %v, want ErrInvalid", err)
	}
	badCN, badKey := issueNode(t, caKey, caDER, "bad node!", time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	dir = writeIdentity(t, badCN, badKey, caPEM)
	if _, err := Load(dir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad CN: err = %v, want ErrInvalid", err)
	}

	// 已过期证书。
	expired, expiredKey := issueNode(t, caKey, caDER, "vm", time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour))
	dir = writeIdentity(t, expired, expiredKey, caPEM)
	if _, err := Load(dir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expired: err = %v, want ErrInvalid", err)
	}
}

func TestCurrentRoundtrip(t *testing.T) {
	if Current() != nil {
		t.Fatal("current should start nil")
	}
	want := &Identity{NodeID: "qg"}
	SetCurrent(want)
	if got := Current(); got != want {
		t.Fatalf("Current = %v, want stored identity", got)
	}
	SetCurrent(nil)
}
