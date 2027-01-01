package db

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
	"phaethon/config"
)

const testProxySecret = "test-proxy-pass"

func testDBKey() ([]byte, string) {
	key := bytes.Repeat([]byte{0x5a}, 32)
	return key, base64.StdEncoding.EncodeToString(key)
}

func clearDBKeyEnv(t *testing.T) {
	t.Setenv("PHAETHON_DB_KEY", "")
	t.Setenv("PHAETHON_DB_KEY_FILE", "")
}

func rawBucketValue(t *testing.T, bucket, key string) []byte {
	t.Helper()
	var out []byte
	err := globalDB.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucket))
		if b == nil {
			return nil
		}
		v := b.Get([]byte(key))
		if v != nil {
			out = append([]byte(nil), v...)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("raw read %s/%s: %v", bucket, key, err)
	}
	return out
}

func TestParseKeyMaterial(t *testing.T) {
	key := bytes.Repeat([]byte{0x11}, 32)
	cases := []string{
		hex.EncodeToString(key),
		base64.StdEncoding.EncodeToString(key),
		base64.RawStdEncoding.EncodeToString(key),
		base64.URLEncoding.EncodeToString(key),
		base64.RawURLEncoding.EncodeToString(key),
		"  " + base64.StdEncoding.EncodeToString(key) + "\n",
	}
	for _, c := range cases {
		got, err := parseKeyMaterial(c)
		if err != nil {
			t.Fatalf("parse %q: %v", c, err)
		}
		if !bytes.Equal(got, key) {
			t.Fatalf("parse %q: key mismatch", c)
		}
	}
	for _, bad := range []string{"", "short", strings.Repeat("z", 64), strings.Repeat("z", 44)} {
		if _, err := parseKeyMaterial(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}

func TestCryptoPlaintextModeUnchanged(t *testing.T) {
	clearDBKeyEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "plain.db")
	if err := Init(path); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer Close()

	p := &config.Proxy{Name: "p1", Type: "trojan", Server: "10.0.0.1", Port: 443, Password: testProxySecret}
	if err := PutProxy(p); err != nil {
		t.Fatalf("PutProxy: %v", err)
	}
	raw := rawBucketValue(t, string(BucketProxies), "p1")
	if !bytes.Contains(raw, []byte(testProxySecret)) {
		t.Fatalf("plaintext mode should store password in clear, got %s", raw)
	}
	got, err := GetProxy("p1")
	if err != nil {
		t.Fatalf("GetProxy: %v", err)
	}
	if got.Password != testProxySecret {
		t.Fatalf("password = %q", got.Password)
	}
}

func TestCryptoEncryptsSensitiveFieldsRoundTrip(t *testing.T) {
	_, b64 := testDBKey()
	t.Setenv("PHAETHON_DB_KEY", b64)
	t.Setenv("PHAETHON_DB_KEY_FILE", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "enc.db")
	if err := Init(path); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer Close()

	// Proxy incl. ws-opts headers
	proxy := &config.Proxy{
		Name:                 "p1",
		Type:                 "trojan",
		Server:               "10.0.0.1",
		Port:                 443,
		Username:             "alice",
		Password:             testProxySecret,
		PrivateKey:           "test-private-key-material",
		PrivateKeyPassphrase: "test-passphrase",
		UUID:                 "11111111-2222-3333-4444-555555555555",
		URL:                  "hysteria2://pw@example.com:443",
		WSOpts: &config.ProxyWSOpts{
			Path:    "/ws",
			Headers: map[string]string{"Authorization": "Bearer hdr-secret", "Host": "example.com"},
		},
	}
	if err := PutProxy(proxy); err != nil {
		t.Fatalf("PutProxy: %v", err)
	}
	raw := rawBucketValue(t, string(BucketProxies), "p1")
	for _, secret := range []string{testProxySecret, "test-private-key-material", "test-passphrase", "555555555555", "hysteria2://pw@example.com:443", "Bearer hdr-secret"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("raw proxy contains plaintext %q: %s", secret, raw)
		}
	}
	if !bytes.Contains(raw, []byte(encPrefix)) {
		t.Fatalf("raw proxy should contain ciphertext marker: %s", raw)
	}
	if !bytes.Contains(raw, []byte(`"p1"`)) || !bytes.Contains(raw, []byte(`"10.0.0.1"`)) {
		t.Fatalf("non-sensitive fields should stay plaintext: %s", raw)
	}
	var rawMap map[string]interface{}
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		t.Fatalf("raw proxy json: %v", err)
	}
	if s, _ := rawMap["password"].(string); !strings.HasPrefix(s, encPrefix) {
		t.Fatalf("password field not encrypted: %v", rawMap["password"])
	}
	if s, _ := rawMap["name"].(string); s != "p1" {
		t.Fatalf("name field should stay plaintext, got %q", s)
	}
	got, err := GetProxy("p1")
	if err != nil {
		t.Fatalf("GetProxy: %v", err)
	}
	if got.Username != "alice" || got.Password != testProxySecret || got.PrivateKey != "test-private-key-material" ||
		got.PrivateKeyPassphrase != "test-passphrase" || got.UUID != proxy.UUID || got.URL != proxy.URL {
		t.Fatalf("proxy roundtrip mismatch: %+v", got)
	}
	if got.WSOpts == nil || got.WSOpts.Headers["Authorization"] != "Bearer hdr-secret" || got.WSOpts.Headers["Host"] != "example.com" {
		t.Fatalf("ws headers roundtrip mismatch: %+v", got.WSOpts)
	}
	list, err := ListProxies()
	if err != nil || len(list) != 1 || list[0].Password != testProxySecret {
		t.Fatalf("ListProxies: %v %+v", err, list)
	}

	// AdminConfig (JSON keys are Go field names)
	if err := PutAdminConfig(&config.AdminConfig{Enabled: true, Addr: "127.0.0.1:39999", Token: "test-admin-token", Username: "admin", Password: "test-admin-pass"}); err != nil {
		t.Fatalf("PutAdminConfig: %v", err)
	}
	adminRaw := rawBucketValue(t, string(BucketAdminConfig), "admin")
	for _, secret := range []string{"test-admin-token", "test-admin-pass", `"admin"`} {
		if bytes.Contains(adminRaw, []byte(secret)) {
			t.Fatalf("raw admin-config contains %q: %s", secret, adminRaw)
		}
	}
	admin, err := GetAdminConfig()
	if err != nil || admin.Token != "test-admin-token" || admin.Password != "test-admin-pass" || admin.Username != "admin" {
		t.Fatalf("GetAdminConfig: %v %+v", err, admin)
	}

	// Subscription URL
	if err := PutSubscription(&config.Subscription{Name: "sub1", URL: "https://provider.example/sub?token=sub-secret-token"}); err != nil {
		t.Fatalf("PutSubscription: %v", err)
	}
	if raw := rawBucketValue(t, string(BucketSubscriptions), "sub1"); bytes.Contains(raw, []byte("sub-secret-token")) {
		t.Fatalf("subscription raw contains plaintext url: %s", raw)
	}
	sub, err := GetSubscription("sub1")
	if err != nil || sub.URL != "https://provider.example/sub?token=sub-secret-token" {
		t.Fatalf("GetSubscription: %v %+v", err, sub)
	}

	// Nested subscription nodes
	nodes := map[string]*config.Proxy{
		"n1": {Name: "n1", Type: "trojan", Server: "10.0.0.2", Port: 443, Password: "sub-node-secret"},
	}
	if err := PutSubscriptionNodes("sub1", nodes); err != nil {
		t.Fatalf("PutSubscriptionNodes: %v", err)
	}
	if raw := rawBucketValue(t, string(BucketSubscriptionNodes), "sub1"); bytes.Contains(raw, []byte("sub-node-secret")) {
		t.Fatalf("subscription nodes raw contains plaintext password: %s", raw)
	}
	gotNodes, err := GetSubscriptionNodes("sub1")
	if err != nil || gotNodes["n1"].Password != "sub-node-secret" {
		t.Fatalf("GetSubscriptionNodes: %v %+v", err, gotNodes)
	}

	// Mapping + reverse config
	if err := PutMapping(&config.Mapping{Name: "m1", Type: "trojan", Port: 8443, Username: "map-user", Password: "test-map-pass"}); err != nil {
		t.Fatalf("PutMapping: %v", err)
	}
	if raw := rawBucketValue(t, string(BucketMappings), "m1"); bytes.Contains(raw, []byte("test-map-pass")) || bytes.Contains(raw, []byte("map-user")) {
		t.Fatalf("mapping raw contains plaintext credentials: %s", raw)
	}
	m1, err := GetMapping("m1")
	if err != nil || m1.Password != "test-map-pass" || m1.Username != "map-user" {
		t.Fatalf("GetMapping: %v %+v", err, m1)
	}
	if err := PutReverseConfig(&config.ReverseConfig{Name: "r1", RegistryUser: "reg-user", RegistryPassword: "test-reg-pass", ListenerUser: "lis-user", ListenerPassword: "test-lis-pass"}); err != nil {
		t.Fatalf("PutReverseConfig: %v", err)
	}
	if raw := rawBucketValue(t, string(BucketReverseConfs), "r1"); bytes.Contains(raw, []byte("test-reg-pass")) || bytes.Contains(raw, []byte("test-lis-pass")) {
		t.Fatalf("reverse raw contains plaintext passwords: %s", raw)
	}
	r1, err := GetReverseConfig("r1")
	if err != nil || r1.RegistryPassword != "test-reg-pass" || r1.ListenerPassword != "test-lis-pass" ||
		r1.RegistryUser != "reg-user" || r1.ListenerUser != "lis-user" {
		t.Fatalf("GetReverseConfig: %v %+v", err, r1)
	}

	// Publish token with nested entries
	pt := &config.PublishToken{
		ID: "pt1", Name: "pt-name", Holder: "node1",
		Entries: []config.PublishEntry{
			{Name: "e1", SourceKind: config.PublishSourceProxy, Username: "test-pub-user", Password: "test-pub-pass", URL: "hysteria2://test-pub-pass@host"},
		},
	}
	if err := PutPublishToken(pt); err != nil {
		t.Fatalf("PutPublishToken: %v", err)
	}
	if raw := rawBucketValue(t, string(BucketPublishTokens), "pt1"); bytes.Contains(raw, []byte("test-pub-pass")) || bytes.Contains(raw, []byte(`"test-pub-user"`)) {
		t.Fatalf("publish token raw contains plaintext credentials: %s", raw)
	}
	gotPT, err := GetPublishToken("pt1")
	if err != nil || gotPT.Entries[0].Password != "test-pub-pass" || gotPT.Entries[0].Username != "test-pub-user" || gotPT.Entries[0].URL != "hysteria2://test-pub-pass@host" {
		t.Fatalf("GetPublishToken: %v %+v", err, gotPT)
	}

	// Raw peer tokens
	if err := PutPeerToken("node-a", "test-peer-token-value"); err != nil {
		t.Fatalf("PutPeerToken: %v", err)
	}
	if raw := rawBucketValue(t, string(BucketPeerTokens), "node-a"); bytes.Contains(raw, []byte("test-peer-token-value")) {
		t.Fatalf("peer token raw contains plaintext: %s", raw)
	}
	tok, err := GetPeerToken("node-a")
	if err != nil || tok != "test-peer-token-value" {
		t.Fatalf("GetPeerToken: %v %q", err, tok)
	}
	allTokens, err := ListPeerTokens()
	if err != nil || allTokens["node-a"] != "test-peer-token-value" {
		t.Fatalf("ListPeerTokens: %v %+v", err, allTokens)
	}

	// []byte secrets: session secret, TLS key, SSH host key
	secret := bytes.Repeat([]byte{0x77}, 32)
	if err := PutSessionSecret(secret); err != nil {
		t.Fatalf("PutSessionSecret: %v", err)
	}
	if raw := rawBucketValue(t, string(BucketRuntimeState), "session-secret"); bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(secret))) {
		t.Fatalf("session secret raw contains plaintext: %s", raw)
	}
	gotSecret, err := GetSessionSecret()
	if err != nil || !bytes.Equal(gotSecret, secret) {
		t.Fatalf("GetSessionSecret: %v", err)
	}
	tlsKey := []byte("TLS-KEY-TEST-MATERIAL")
	if err := PutTLSKey(tlsKey); err != nil {
		t.Fatalf("PutTLSKey: %v", err)
	}
	if raw := rawBucketValue(t, string(BucketRuntimeState), "tls-key"); bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(tlsKey))) {
		t.Fatalf("tls key raw contains plaintext: %s", raw)
	}
	gotTLSKey, err := GetTLSKey()
	if err != nil || !bytes.Equal(gotTLSKey, tlsKey) {
		t.Fatalf("GetTLSKey: %v", err)
	}
	hostKey := []byte("SSH-HOST-KEY-TEST-MATERIAL")
	if err := PutSSHHostKey(hostKey); err != nil {
		t.Fatalf("PutSSHHostKey: %v", err)
	}
	if raw := rawBucketValue(t, string(BucketSSH), string(sshHostKeyItem)); bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(hostKey))) {
		t.Fatalf("ssh host key raw contains plaintext: %s", raw)
	}
	gotHostKey, err := GetSSHHostKey()
	if err != nil || !bytes.Equal(gotHostKey, hostKey) {
		t.Fatalf("GetSSHHostKey: %v", err)
	}

	// Public TLS cert stays plaintext-friendly (legacy []byte format unchanged)
	cert := []byte("-----BEGIN CERTIFICATE-----\npublic-cert\n-----END CERTIFICATE-----")
	if err := PutTLSCertificate(cert); err != nil {
		t.Fatalf("PutTLSCertificate: %v", err)
	}
	gotCert, err := GetTLSCertificate()
	if err != nil || !bytes.Equal(gotCert, cert) {
		t.Fatalf("GetTLSCertificate: %v", err)
	}
}

func TestCryptoLegacyPlaintextMigrationAndCompact(t *testing.T) {
	clearDBKeyEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "legacy.db")

	if err := Init(path); err != nil {
		t.Fatalf("Init: %v", err)
	}
	proxy := &config.Proxy{Name: "legacy-p1", Type: "trojan", Server: "10.0.0.9", Port: 443, Password: testProxySecret}
	if err := PutProxy(proxy); err != nil {
		t.Fatalf("PutProxy: %v", err)
	}
	if err := PutPeerToken("legacy-node", "test-legacy-token-value"); err != nil {
		t.Fatalf("PutPeerToken: %v", err)
	}
	secret := bytes.Repeat([]byte{0x33}, 32)
	if err := PutSessionSecret(secret); err != nil {
		t.Fatalf("PutSessionSecret: %v", err)
	}
	hostKey := []byte("SSH-LEGACY-HOST-KEY-TEST")
	if err := PutSSHHostKey(hostKey); err != nil {
		t.Fatalf("PutSSHHostKey: %v", err)
	}
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	fileData, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read db file: %v", err)
	}
	if !bytes.Contains(fileData, []byte(testProxySecret)) || !bytes.Contains(fileData, []byte("test-legacy-token-value")) {
		t.Fatalf("precondition: legacy DB should contain plaintext secrets")
	}

	_, b64 := testDBKey()
	t.Setenv("PHAETHON_DB_KEY", b64)
	if err := Init(path); err != nil {
		t.Fatalf("Init with key on legacy DB: %v", err)
	}
	// Plaintext remains readable before migration.
	if got, err := GetProxy("legacy-p1"); err != nil || got.Password != testProxySecret {
		t.Fatalf("legacy read with key: %v %+v", err, got)
	}
	if err := EnsureEncryptedAtRest(); err != nil {
		t.Fatalf("EnsureEncryptedAtRest: %v", err)
	}
	// After migration every reader still sees plaintext.
	if got, err := GetProxy("legacy-p1"); err != nil || got.Password != testProxySecret {
		t.Fatalf("GetProxy after migration: %v %+v", err, got)
	}
	if tok, err := GetPeerToken("legacy-node"); err != nil || tok != "test-legacy-token-value" {
		t.Fatalf("GetPeerToken after migration: %v %q", err, tok)
	}
	if gotSecret, err := GetSessionSecret(); err != nil || !bytes.Equal(gotSecret, secret) {
		t.Fatalf("GetSessionSecret after migration: %v", err)
	}
	if gotKey, err := GetSSHHostKey(); err != nil || !bytes.Equal(gotKey, hostKey) {
		t.Fatalf("GetSSHHostKey after migration: %v", err)
	}
	if raw := rawBucketValue(t, string(BucketProxies), "legacy-p1"); bytes.Contains(raw, []byte(testProxySecret)) {
		t.Fatalf("raw record still contains plaintext after migration: %s", raw)
	}
	meta, err := readCryptoMeta(globalDB)
	if err != nil || meta == nil || !meta.Compacted {
		t.Fatalf("meta should be compacted: %v %+v", err, meta)
	}
	if err := EnsureEncryptedAtRest(); err != nil {
		t.Fatalf("second EnsureEncryptedAtRest: %v", err)
	}
	if err := Close(); err != nil {
		t.Fatalf("Close after migration: %v", err)
	}
	fileData, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read db file after migration: %v", err)
	}
	for _, secretText := range []string{testProxySecret, "test-legacy-token-value", "SSH-LEGACY-HOST-KEY-TEST", base64.StdEncoding.EncodeToString(secret)} {
		if bytes.Contains(fileData, []byte(secretText)) {
			t.Fatalf("compacted DB file still contains plaintext %q", secretText)
		}
	}
	if !bytes.Contains(fileData, []byte(encPrefix)) {
		t.Fatalf("compacted DB file should contain encrypted values")
	}
}

func TestCryptoKeyValidationFailures(t *testing.T) {
	clearDBKeyEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "keys.db")
	_, b64 := testDBKey()
	t.Setenv("PHAETHON_DB_KEY", b64)
	if err := Init(path); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if err := PutProxy(&config.Proxy{Name: "p1", Type: "trojan", Server: "10.0.0.1", Port: 443, Password: testProxySecret}); err != nil {
		t.Fatalf("PutProxy: %v", err)
	}
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Missing key on encrypted DB must fail fast.
	t.Setenv("PHAETHON_DB_KEY", "")
	if err := Init(path); err == nil {
		Close()
		t.Fatalf("Init without key on encrypted DB should fail")
	}

	// Wrong key must fail fast.
	other := bytes.Repeat([]byte{0x99}, 32)
	t.Setenv("PHAETHON_DB_KEY", base64.StdEncoding.EncodeToString(other))
	if err := Init(path); err == nil {
		Close()
		t.Fatalf("Init with wrong key should fail")
	}

	// Correct key works again.
	t.Setenv("PHAETHON_DB_KEY", b64)
	if err := Init(path); err != nil {
		t.Fatalf("Init with correct key: %v", err)
	}
	defer Close()
	got, err := GetProxy("p1")
	if err != nil || got.Password != testProxySecret {
		t.Fatalf("GetProxy: %v %+v", err, got)
	}
}

func TestCryptoAADBindsRecordPath(t *testing.T) {
	_, b64 := testDBKey()
	t.Setenv("PHAETHON_DB_KEY", b64)
	t.Setenv("PHAETHON_DB_KEY_FILE", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "aad.db")
	if err := Init(path); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer Close()

	for _, name := range []string{"p1", "p2"} {
		if err := PutProxy(&config.Proxy{Name: name, Type: "trojan", Server: "10.0.0.1", Port: 443, Password: testProxySecret}); err != nil {
			t.Fatalf("PutProxy %s: %v", name, err)
		}
	}
	raw1 := rawBucketValue(t, string(BucketProxies), "p1")
	raw2 := rawBucketValue(t, string(BucketProxies), "p2")
	var m1, m2 map[string]interface{}
	if err := json.Unmarshal(raw1, &m1); err != nil {
		t.Fatalf("unmarshal raw1: %v", err)
	}
	if err := json.Unmarshal(raw2, &m2); err != nil {
		t.Fatalf("unmarshal raw2: %v", err)
	}
	m1["password"] = m2["password"]
	tampered, err := json.Marshal(m1)
	if err != nil {
		t.Fatalf("marshal tampered: %v", err)
	}
	if err := globalDB.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(BucketProxies).Put([]byte("p1"), tampered)
	}); err != nil {
		t.Fatalf("tamper put: %v", err)
	}
	if _, err := GetProxy("p1"); err == nil {
		t.Fatalf("GetProxy should fail when ciphertext is moved across records")
	}
}

func TestCryptoKeyFilePermissionsUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permission check not applicable on windows")
	}
	clearDBKeyEnv(t)
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "db.key")
	_, b64 := testDBKey()
	if err := os.WriteFile(keyPath, []byte(b64+"\n"), 0644); err != nil {
		t.Fatalf("write key: %v", err)
	}
	t.Setenv("PHAETHON_DB_KEY_FILE", keyPath)
	dbPath := filepath.Join(dir, "perm.db")
	if err := Init(dbPath); err == nil {
		Close()
		t.Fatalf("Init should reject world-readable key file")
	}
	if err := os.Chmod(keyPath, 0600); err != nil {
		t.Fatalf("chmod key: %v", err)
	}
	if err := Init(dbPath); err != nil {
		t.Fatalf("Init with 0600 key file: %v", err)
	}
	defer Close()
	if !cryptoEnabled() {
		t.Fatalf("crypto should be enabled with key file")
	}
	// sanity: writes work
	if err := PutProxy(&config.Proxy{Name: "p1", Type: "trojan", Server: "10.0.0.1", Port: 443, Password: testProxySecret}); err != nil {
		t.Fatalf("PutProxy: %v", err)
	}
	if got, err := GetProxy("p1"); err != nil || got.Password != testProxySecret {
		t.Fatalf("GetProxy: %v %+v", err, got)
	}
	// ensure unused import guard
	_ = time.Second
}
