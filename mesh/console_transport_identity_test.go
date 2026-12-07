package mesh

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"phaethon/identity"
)

// testCA 生成测试 CA，返回私钥、DER、PEM、CertPool。
func testCA(t *testing.T) (*ecdsa.PrivateKey, []byte, []byte, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ca key: %v", err)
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
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pemBytes)
	return key, der, pemBytes, pool
}

// issueTestCert 用指定 CA 签发双用证书（CN 可指定），返回 tls.Certificate 与 PEM。
func issueTestCert(t *testing.T, caKey *ecdsa.PrivateKey, caDER []byte, cn string) (tls.Certificate, []byte, []byte) {
	t.Helper()
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca: %v", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("issue %s: %v", cn, err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("x509 key pair: %v", err)
	}
	return cert, certPEM, keyPEM
}

func newTestIdentity(t *testing.T, nodeID string, caKey *ecdsa.PrivateKey, caDER []byte, caPool *x509.CertPool) *identity.Identity {
	t.Helper()
	_, certPEM, keyPEM := issueTestCert(t, caKey, caDER, nodeID)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	id, err := identity.Parse(certPEM, keyPEM, caPEM)
	if err != nil {
		t.Fatalf("identity.Parse: %v", err)
	}
	return id
}

// startTLSServer 起一个 TLS 测试服务；返回拨号地址。
func startTLSServer(t *testing.T, srvCert tls.Certificate, clientCAs *x509.CertPool, clientAuth tls.ClientAuthType, peerCN *atomic.Value) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	tlsLn := tls.NewListener(ln, &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    clientCAs,
		ClientAuth:   clientAuth,
		MinVersion:   tls.VersionTLS12,
	})
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 && peerCN != nil {
			peerCN.Store(r.TLS.PeerCertificates[0].Subject.CommonName)
		}
		fmt.Fprint(w, "ok")
	})
	srv := &http.Server{Handler: mux, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second}
	go srv.Serve(tlsLn)
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().String()
}

func consoleDialFn(t *testing.T, host string) func(network, addr string) (net.Conn, error) {
	return func(network, addr string) (net.Conn, error) {
		return net.Dial(network, host)
	}
}

func TestConsoleTransportVerifiesPeerAndPresentsClient(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)

	clientID := newTestIdentity(t, "nodeA", caKey, caDER, caPool)
	identity.SetCurrent(clientID)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	srvCert, _, _ := issueTestCert(t, caKey, caDER, "nodeB")
	var peerCN atomic.Value
	host := startTLSServer(t, srvCert, caPool, tls.RequireAnyClientCert, &peerCN)

	tr := &consoleTransport{
		dialFn: consoleDialFn(t, host),
		tlsCfg: consoleTLSConfigForNode("nodeB", clientID),
	}
	client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	resp, err := client.Get("https://" + host + "/")
	if err != nil {
		t.Fatalf("good peer should pass: %v", err)
	}
	resp.Body.Close()
	if got, _ := peerCN.Load().(string); got != "nodeA" {
		t.Fatalf("server saw client CN %q, want nodeA（mTLS 客户端认证缺失）", got)
	}
}

func TestConsoleTransportRejectsWrongCN(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)

	clientID := newTestIdentity(t, "nodeA", caKey, caDER, caPool)
	identity.SetCurrent(clientID)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	// 对端是真节点 nodeB 的证书，但客户端期望的是 nodeX → 必须拒绝。
	srvCert, _, _ := issueTestCert(t, caKey, caDER, "nodeB")
	host := startTLSServer(t, srvCert, nil, tls.NoClientCert, nil)

	tr := &consoleTransport{
		dialFn: consoleDialFn(t, host),
		tlsCfg: consoleTLSConfigForNode("nodeX", clientID),
	}
	client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	_, err := client.Get("https://" + host + "/")
	if err == nil {
		t.Fatal("CN mismatch must fail")
	}
	if !strings.Contains(err.Error(), "nodeX") {
		t.Fatalf("error should name expected node: %v", err)
	}
}

func TestConsoleTransportRejectsForeignCA(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	clientID := newTestIdentity(t, "nodeA", caKey, caDER, caPool)
	identity.SetCurrent(clientID)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	// 冒充者的证书由另一个 CA 签发 → 链验必须拒绝。
	foreignKey, foreignCADER, _, _ := testCA(t)
	srvCert, _, _ := issueTestCert(t, foreignKey, foreignCADER, "nodeB")
	host := startTLSServer(t, srvCert, nil, tls.NoClientCert, nil)

	tr := &consoleTransport{
		dialFn: consoleDialFn(t, host),
		tlsCfg: consoleTLSConfigForNode("nodeB", clientID),
	}
	client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	if _, err := client.Get("https://" + host + "/"); err == nil {
		t.Fatal("foreign CA cert must fail")
	}
}

func TestConsoleTransportNoPlaintextFallback(t *testing.T) {
	caKey, caDER, _, caPool := testCA(t)
	clientID := newTestIdentity(t, "nodeA", caKey, caDER, caPool)
	identity.SetCurrent(clientID)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	// 目标是纯 HTTP 服务（无 TLS）→ 必须失败，且只连一次（无明文重试）。
	var conns atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "PLAINTEXT")
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	tr := &consoleTransport{
		dialFn: func(network, addr string) (net.Conn, error) {
			conns.Add(1)
			return net.Dial(network, ln.Addr().String())
		},
		tlsCfg: consoleTLSConfigForNode("nodeB", clientID),
	}
	client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	if _, err := client.Get("https://" + ln.Addr().String() + "/"); err == nil {
		t.Fatal("plaintext target must fail（D6 禁明文降级）")
	}
	if got := conns.Load(); got != 1 {
		t.Fatalf("connection attempts = %d, want 1（不得明文重试）", got)
	}
}

func TestConsoleTransportUnverifiedWithoutIdentity(t *testing.T) {
	caKey, caDER, _, _ := testCA(t)
	srvCert, _, _ := issueTestCert(t, caKey, caDER, "nodeB")
	host := startTLSServer(t, srvCert, nil, tls.NoClientCert, nil)

	// optional 混跑：本节点未部署身份 → TLS 但跳过校验，仍然可用。
	identity.SetCurrent(nil)
	cfg := consoleTLSConfigForNode("nodeB", nil)
	if !cfg.InsecureSkipVerify {
		t.Fatal("no-identity config must skip verification (optional mode)")
	}
	tr := &consoleTransport{dialFn: consoleDialFn(t, host), tlsCfg: cfg}
	client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	resp, err := client.Get("https://" + host + "/")
	if err != nil {
		t.Fatalf("optional mode should still work over TLS: %v", err)
	}
	resp.Body.Close()
}
