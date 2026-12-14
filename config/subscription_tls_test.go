package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// meshCAServer starts an HTTPS test server whose certificate is signed by an
// ephemeral CA that represents the mesh CA (absent from the OS trust store).
func meshCAServer(t *testing.T, body string) (*httptest.Server, *x509.Certificate) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test mesh CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "ms9"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		DNSNames:     []string{"localhost"},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{
		Certificate: [][]byte{leafDER},
		PrivateKey:  leafKey,
	}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, caCert
}

func TestFetchSubscriptionWithRootsTrustsMeshCA(t *testing.T) {
	srv, caCert := meshCAServer(t, "proxies: []\n")

	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	body, err := FetchSubscriptionWithRoots(srv.URL, nil, pool)
	if err != nil {
		t.Fatalf("fetch with mesh CA roots: %v", err)
	}
	if body != "proxies: []\n" {
		t.Fatalf("body=%q", body)
	}
}

func TestFetchSubscriptionRejectsUntrustedMeshCA(t *testing.T) {
	srv, _ := meshCAServer(t, "proxies: []\n")

	if _, err := FetchSubscription(srv.URL, nil); err == nil {
		t.Fatal("expected TLS verification failure without mesh CA, got nil")
	}
}

func TestFetchSubscriptionWithRootsPlainHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("http://example.com:8080#node"))
	}))
	t.Cleanup(srv.Close)

	body, err := FetchSubscriptionWithRoots(srv.URL, nil, nil)
	if err != nil {
		t.Fatalf("fetch plain http: %v", err)
	}
	if body != "http://example.com:8080#node" {
		t.Fatalf("body=%q", body)
	}
}
