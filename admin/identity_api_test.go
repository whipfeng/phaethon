package admin

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"phaethon/db"
	"phaethon/identity"
	"phaethon/mesh"
)

// rosterAPIgenCA 测试用 mesh CA（语义同 ca-issue init：ECDSA P-256）。
func rosterAPIgenCA(t *testing.T) (*ecdsa.PrivateKey, *x509.Certificate) {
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
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse ca: %v", err)
	}
	return key, cert
}

// rosterAPIissueNode 用 CA 签发双用节点证书，返回 PEM。
func rosterAPIissueNode(t *testing.T, caKey crypto.PrivateKey, caCert *x509.Certificate, cn string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen node key: %v", err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, caCert, &key.PublicKey, caKey.(*ecdsa.PrivateKey))
	if err != nil {
		t.Fatalf("issue node: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

// TestIdentityPolicyAPI：授权策略注入端到端——验签入 LSDB，GET 可回读；
// 坏签名/旧 epoch 被拒（设计 §8.1 部署机下发入口）。
func TestIdentityPolicyAPI(t *testing.T) {
	if err := db.Init(filepath.Join(t.TempDir(), "policy-api-test.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	caKey, caCert := rosterAPIgenCA(t)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw})
	nodeCert, nodeKey := rosterAPIissueNode(t, caKey, caCert, "self")
	id, err := identity.Parse(nodeCert, nodeKey, caPEM)
	if err != nil {
		t.Fatalf("identity.Parse: %v", err)
	}
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	s := NewAdminServer(nil)
	_, meshSubnet, _ := net.ParseCIDR("100.0.0.0/16")
	mgr := mesh.NewMeshManager("self", mesh.DeriveVIPFromSubnet(meshSubnet), nil, meshSubnet, "100.0.0.0/16", nil, nil, meshSubnet, 24)
	s.consoleMesh = mgr
	handler := s.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handleIdentityPolicy(w, r)
	}))

	policy := identity.PolicyLSA{
		Epoch:    1,
		Signer:   "mesh-ca",
		Entries:  []identity.PolicyEntry{{NodeID: "nodeX", Subnet: "198.51.100.0/24", Prefixes: []string{"203.0.113.0/24"}}},
		IssuedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := identity.SignPolicy(caKey, &policy); err != nil {
		t.Fatalf("sign: %v", err)
	}

	body, _ := json.Marshal(policy)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/identity/policy", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST policy: status %d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/identity/policy", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET policy: status %d", rec.Code)
	}
	var out struct {
		Policy *identity.PolicyLSA `json:"policy"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Policy == nil || out.Policy.Epoch != 1 {
		t.Fatalf("GET policy = %s", rec.Body.String())
	}

	bad := policy
	bad.Epoch = 2
	bad.Entries = append(bad.Entries, identity.PolicyEntry{NodeID: "attacker", Subnet: "192.0.2.0/24"})
	body, _ = json.Marshal(bad)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/identity/policy", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST forged policy: status %d, want 400", rec.Code)
	}
}

// TestIdentityRosterAPI：名单注入端到端——ca-issue 语义的 JSON 进，验签入
// LSDB，GET 可回读；坏签名/旧 epoch 被拒（设计 §8 部署机下发入口）。
func TestIdentityRosterAPI(t *testing.T) {
	if err := db.Init(filepath.Join(t.TempDir(), "roster-api-test.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	caKey, caCert := rosterAPIgenCA(t)
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw})
	nodeCert, nodeKey := rosterAPIissueNode(t, caKey, caCert, "self")
	id, err := identity.Parse(nodeCert, nodeKey, caPEM)
	if err != nil {
		t.Fatalf("identity.Parse: %v", err)
	}
	identity.SetCurrent(id)
	t.Cleanup(func() { identity.SetCurrent(nil) })

	s := NewAdminServer(nil)
	_, meshSubnet, _ := net.ParseCIDR("100.0.0.0/16")
	mgr := mesh.NewMeshManager("self", mesh.DeriveVIPFromSubnet(meshSubnet), nil, meshSubnet, "100.0.0.0/16", nil, nil, meshSubnet, 24)
	s.consoleMesh = mgr
	handler := s.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handleIdentityRoster(w, r)
	}))

	roster := identity.RosterLSA{
		Epoch:    1,
		Entries:  []identity.RosterEntry{{NodeID: "nodeX", Fingerprint: "aa"}},
		IssuedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := identity.SignRoster(caKey, &roster); err != nil {
		t.Fatalf("sign: %v", err)
	}

	// POST 合法名单 → 200。
	body, _ := json.Marshal(roster)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/identity/roster", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST roster: status %d body=%s", rec.Code, rec.Body.String())
	}

	// GET 回读 → epoch/entries 一致。
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/identity/roster", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET roster: status %d", rec.Code)
	}
	var out struct {
		Roster *identity.RosterLSA `json:"roster"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Roster == nil || out.Roster.Epoch != 1 {
		t.Fatalf("GET roster = %s", rec.Body.String())
	}

	// POST 篡改签名 → 400。
	bad := roster
	bad.Epoch = 2
	bad.Entries = append(bad.Entries, identity.RosterEntry{NodeID: "attacker", Fingerprint: "ff"})
	body, _ = json.Marshal(bad)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/identity/roster", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST forged roster: status %d, want 400", rec.Code)
	}

	// POST epoch 0 → 400。
	stale := roster
	stale.Epoch = 0
	if err := identity.SignRoster(caKey, &stale); err != nil {
		t.Fatalf("sign stale: %v", err)
	}
	body, _ = json.Marshal(stale)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/identity/roster", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST stale roster: status %d, want 400", rec.Code)
	}
}
