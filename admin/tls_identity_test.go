package admin

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"phaethon/identity"
)

// genTestIdentity 生成本地测试用节点身份（CA + 双用节点证书）。
func genTestIdentity(t *testing.T, nodeID string) *identity.Identity {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ca key: %v", err)
	}
	caTpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "phaethon-mesh-ca"},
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

// TestBuildTLSConfigFromIdentity：admin TLS 缺省走 identity/ 证书（一套文件双用），
// ClientCA 池来自同一 mesh CA，mTLS 行为与文件 CA 分支一致。
func TestBuildTLSConfigFromIdentity(t *testing.T) {
	id := genTestIdentity(t, "vm")
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	cfg := buildTLSConfigFromIdentity(id, true)
	if len(cfg.Certificates) != 1 {
		t.Fatalf("certificates = %d, want 1", len(cfg.Certificates))
	}
	if cfg.Certificates[0].Leaf == nil || cfg.Certificates[0].Leaf.Subject.CommonName != "vm" {
		t.Fatal("serving cert is not the identity cert (CN=vm)")
	}
	if cfg.ClientCAs == nil {
		t.Fatal("ClientCAs must be set to the identity CA pool")
	}
	if !cfg.ClientCAs.AppendCertsFromPEM(id.CACertPEM) {
		t.Fatal("identity CA pool does not verify its own CA")
	}
	if cfg.ClientAuth != tls.VerifyClientCertIfGiven {
		t.Fatalf("ClientAuth = %v, want VerifyClientCertIfGiven", cfg.ClientAuth)
	}
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %v", cfg.MinVersion)
	}

	// authEnabled=false：OS 监听保持"密码免密"语义，mTLS 仍请求客户端证书。
	cfg2 := buildTLSConfigFromIdentity(id, false)
	if cfg2.ClientAuth != tls.VerifyClientCertIfGiven {
		t.Fatalf("auth-disabled ClientAuth = %v, want VerifyClientCertIfGiven", cfg2.ClientAuth)
	}
}
