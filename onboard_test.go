package main

import (
	"archive/zip"
	"bytes"
	"crypto/aes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"phaethon/pkg/signing"
)

func buildZip(t *testing.T, entries map[string][]byte, symlinks map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range symlinks {
		h := &zip.FileHeader{Name: name, Method: zip.Store}
		h.SetMode(os.ModeSymlink | 0777)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(target)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func validBundleEntries() map[string][]byte {
	files := map[string][]byte{
		"identity/node.key":    []byte("key"),
		"identity/node.crt":    []byte("crt"),
		"identity/ca.crt":      []byte("ca"),
		"identity/roster.json": []byte("{}"),
		"identity/policy.json": []byte("{}"),
		"README.txt":           []byte("readme"),
	}
	var lines []string
	for name, data := range files {
		sum := sha256.Sum256(data)
		lines = append(lines, fmt.Sprintf("%s  %s", hex.EncodeToString(sum[:]), name))
	}
	files["SHA256SUMS"] = []byte(strings.Join(lines, "\n") + "\n")
	return files
}

func TestReadOnboardZipAcceptsValidBundle(t *testing.T) {
	files, err := readOnboardZip(buildZip(t, validBundleEntries(), nil))
	if err != nil {
		t.Fatalf("valid bundle rejected: %v", err)
	}
	if string(files["identity/ca.crt"]) != "ca" {
		t.Fatal("ca.crt not extracted")
	}
}

func TestReadOnboardZipRejectsUnsafeEntries(t *testing.T) {
	cases := map[string]map[string][]byte{
		"traversal": {"../evil": []byte("x")},
		"absolute":  {"/etc/evil": []byte("x")},
		"drive":     {"C:/evil": []byte("x")},
		"backslash": {`identity\..\evil`: []byte("x")},
		"unlisted":  {"identity/extra": []byte("x")},
	}
	for name, entries := range cases {
		base := validBundleEntries()
		for k, v := range entries {
			base[k] = v
		}
		if _, err := readOnboardZip(buildZip(t, base, nil)); err == nil {
			t.Errorf("%s: unsafe entry accepted", name)
		}
	}
}

func TestReadOnboardZipRejectsSymlink(t *testing.T) {
	base := validBundleEntries()
	if _, err := readOnboardZip(buildZip(t, base, map[string]string{"identity/link": "/etc/passwd"})); err == nil {
		t.Fatal("symlink accepted")
	}
}

func TestReadOnboardZipRejectsSumMismatch(t *testing.T) {
	base := validBundleEntries()
	base["SHA256SUMS"] = []byte(strings.Repeat("0", 64) + "  identity/ca.crt\n")
	if _, err := readOnboardZip(buildZip(t, base, nil)); err == nil {
		t.Fatal("bad SHA256SUMS accepted")
	}
}

func TestReadOnboardZipRejectsMissingSumCoverage(t *testing.T) {
	base := validBundleEntries()
	base["SHA256SUMS"] = bytes.TrimSpace(base["SHA256SUMS"])
	var kept []string
	for _, line := range strings.Split(string(base["SHA256SUMS"]), "\n") {
		if line != "" && !strings.HasSuffix(line, "identity/policy.json") {
			kept = append(kept, line)
		}
	}
	base["SHA256SUMS"] = []byte(strings.Join(kept, "\n") + "\n")
	if _, err := readOnboardZip(buildZip(t, base, nil)); err == nil {
		t.Fatal("uncovered entry accepted")
	}
}

func TestSafeOnboardEntryName(t *testing.T) {
	ok := []string{"identity/node.crt", "README.txt", "SHA256SUMS", "identity/roster-ca.crt"}
	for _, name := range ok {
		if _, err := safeOnboardEntryName(name); err != nil {
			t.Errorf("%q rejected: %v", name, err)
		}
	}
	bad := []string{"../x", "/x", "C:/x", `a\..\b`, "identity/a/b", "other.txt"}
	for _, name := range bad {
		if _, err := safeOnboardEntryName(name); err == nil {
			t.Errorf("%q accepted", name)
		}
	}
}

func TestPkcs7UnpadStrict(t *testing.T) {
	if _, err := pkcs7Unpad([]byte{1, 2, 3}, aes.BlockSize); err == nil {
		t.Fatal("non-block-aligned input accepted")
	}
	bad := bytes.Repeat([]byte{7}, aes.BlockSize)
	bad[aes.BlockSize-1] = 3
	if _, err := pkcs7Unpad(bad, aes.BlockSize); err == nil {
		t.Fatal("inconsistent padding accepted")
	}
	good := append(bytes.Repeat([]byte{1}, aes.BlockSize-2), 2, 2)
	out, err := pkcs7Unpad(good, aes.BlockSize)
	if err != nil || len(out) != aes.BlockSize-2 {
		t.Fatalf("valid padding rejected: len=%d err=%v", len(out), err)
	}
}

// TestOpensslDecryptInterop 用真实 openssl 生成密文，验证客户端解码兼容。
func TestOpensslDecryptInterop(t *testing.T) {
	openssl, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("openssl not available")
	}
	dir := t.TempDir()
	in := filepath.Join(dir, "plain")
	out := filepath.Join(dir, "cipher")
	plain := []byte("phaethon onboarding interop vector\n")
	if err := os.WriteFile(in, plain, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(openssl, "enc", "-aes-256-cbc", "-pbkdf2", "-iter", "200000",
		"-salt", "-in", in, "-out", out, "-pass", "env:PHAETHON_TEST_PASS")
	cmd.Env = append(os.Environ(), "PHAETHON_TEST_PASS=test-pass-123")
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("openssl encrypt: %v: %s", err, msg)
	}
	ciphertext, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	got, err := opensslDecrypt(ciphertext, []byte("test-pass-123"))
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("roundtrip mismatch: %q", got)
	}
	if _, err := opensslDecrypt(ciphertext, []byte("wrong-pass")); err == nil {
		t.Fatal("wrong passphrase accepted")
	}
}

// TestOnboardTokenHolderIsNotTargetNode 回归：token 里的 holder（签发/入口节点）
// 与被入网目标节点（manifest node_id）本就不同，客户端不得要求二者一致。
func TestOnboardTokenHolderIsNotTargetNode(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/manifest.json") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"node_id":    "testwin",
				"ca_sha256":  strings.Repeat("a", 64),
				"expires_at": nil,
				"bundle": map[string]interface{}{
					"name":   "bundle.enc",
					"sha256": strings.Repeat("a", 64),
					"size":   16,
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	oldClient := newOnboardHTTPClient
	newOnboardHTTPClient = func() *http.Client { return srv.Client() }
	t.Cleanup(func() { newOnboardHTTPClient = oldClient })

	token := "pho_ylaio~" + strings.Repeat("k", 32)
	err := performOnboard(srv.URL, token, "", t.TempDir(), true)
	if err == nil {
		t.Fatal("expected failure after manifest")
	}
	if strings.Contains(err.Error(), "不一致") {
		t.Fatalf("holder/target still conflated: %v", err)
	}
	if !strings.Contains(err.Error(), "binary") {
		t.Fatalf("did not proceed to binary verification: %v", err)
	}
}

func TestFinishOnboardStartsServiceWhenIdle(t *testing.T) {
	dir := t.TempDir()
	oldProbe, oldStart := probeOnboardInstanceLock, startOnboardService
	t.Cleanup(func() { probeOnboardInstanceLock, startOnboardService = oldProbe, oldStart })

	probeOnboardInstanceLock = func(string) bool { return true }
	var started bool
	var startedExe, startedWorkdir string
	startOnboardService = func(exe, workdir string) error {
		started, startedExe, startedWorkdir = true, exe, workdir
		return nil
	}
	if err := finishOnboard(dir, "n1", false); err != nil {
		t.Fatal(err)
	}
	if !started {
		t.Fatal("idle workdir must start the service")
	}
	if startedWorkdir != dir || startedExe == "" {
		t.Fatalf("start args exe=%q workdir=%q", startedExe, startedWorkdir)
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "state", "restart-request")); !os.IsNotExist(err) {
		t.Fatal("must not leave restart-request when starting directly")
	}
}

func TestFinishOnboardRequestsRestartWhenRunning(t *testing.T) {
	dir := t.TempDir()
	oldProbe, oldStart := probeOnboardInstanceLock, startOnboardService
	t.Cleanup(func() { probeOnboardInstanceLock, startOnboardService = oldProbe, oldStart })

	probeOnboardInstanceLock = func(string) bool { return false }
	startOnboardService = func(string, string) error {
		t.Fatal("must not start a second instance when one is running")
		return nil
	}
	if err := finishOnboard(dir, "n1", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "state", "restart-request")); err != nil {
		t.Fatalf("restart-request missing: %v", err)
	}
}

func TestFinishOnboardNoRestartDoesNothing(t *testing.T) {
	dir := t.TempDir()
	oldProbe, oldStart := probeOnboardInstanceLock, startOnboardService
	t.Cleanup(func() { probeOnboardInstanceLock, startOnboardService = oldProbe, oldStart })

	probeOnboardInstanceLock = func(string) bool {
		t.Fatal("must not probe with --no-restart")
		return true
	}
	startOnboardService = func(string, string) error {
		t.Fatal("must not start with --no-restart")
		return nil
	}
	if err := finishOnboard(dir, "n1", true); err != nil {
		t.Fatal(err)
	}
}

func TestConsumeRestartRequest(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if consumeRestartRequest() {
		t.Fatal("missing request reported consumed")
	}
	if err := os.MkdirAll(filepath.Join("data", "state"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(restartRequestPath, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if !consumeRestartRequest() {
		t.Fatal("request not consumed")
	}
	if _, err := os.Stat(restartRequestPath); !os.IsNotExist(err) {
		t.Fatal("request file still present")
	}
}

func signedOnboardBinary(t *testing.T, self []byte) (*onboardManifestBinary, ed25519.PublicKey) {
	t.Helper()
	pub, priv := signing.GenerateTestKeyPair()
	meta := signing.PackageMeta{Version: "v-test", Platform: "windows", Arch: "amd64"}
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	sig := signing.SignData(self, metaJSON, priv)
	sum := sha256.Sum256(self)
	return &onboardManifestBinary{
		Name:            "phaethon.exe",
		OS:              "windows",
		Arch:            "amd64",
		Version:         "v-test",
		SHA256:          hex.EncodeToString(sum[:]),
		Size:            int64(len(self)),
		MetaBase64:      base64.StdEncoding.EncodeToString(metaJSON),
		SignatureBase64: base64.StdEncoding.EncodeToString(sig),
	}, pub
}

func TestVerifyOnboardBytes(t *testing.T) {
	self := []byte("the-running-executable-bytes")
	b, pub := signedOnboardBinary(t, self)
	meta, err := verifyOnboardBytes(self, b, []ed25519.PublicKey{pub})
	if err != nil {
		t.Fatalf("valid binary rejected: %v", err)
	}
	if meta == nil || meta.Version != "v-test" {
		t.Fatalf("verified meta = %+v, want signed meta", meta)
	}

	tampered := append([]byte(nil), self...)
	tampered[0] ^= 0xff
	if _, err := verifyOnboardBytes(tampered, b, []ed25519.PublicKey{pub}); err == nil {
		t.Fatal("tampered binary accepted")
	}
	if _, err := verifyOnboardBytes(self[:len(self)-1], b, []ed25519.PublicKey{pub}); err == nil {
		t.Fatal("size mismatch accepted")
	}

	badMeta := *b
	badMeta.MetaBase64 = base64.StdEncoding.EncodeToString([]byte(`{"version":"evil"}`))
	if _, err := verifyOnboardBytes(self, &badMeta, []ed25519.PublicKey{pub}); err == nil {
		t.Fatal("tampered meta accepted")
	}
	missing := *b
	missing.MetaBase64 = ""
	if _, err := verifyOnboardBytes(self, &missing, []ed25519.PublicKey{pub}); err == nil {
		t.Fatal("missing meta accepted")
	}
	if _, err := verifyOnboardBytes(self, nil, []ed25519.PublicKey{pub}); err == nil {
		t.Fatal("nil binary section accepted")
	}

	otherPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyOnboardBytes(self, b, []ed25519.PublicKey{otherPub}); err == nil {
		t.Fatal("wrong key accepted")
	}
}

// 资产清单必须来自已验签的 meta，而不是入口可篡改的 manifest 字段。
func TestVerifyOnboardBytesReturnsSignedAssets(t *testing.T) {
	self := []byte("exe-with-assets")
	pub, priv := signing.GenerateTestKeyPair()
	asset := []byte("dll-bytes")
	assetSum := sha256.Sum256(asset)
	meta := signing.PackageMeta{
		Version: "v-assets", Platform: "windows", Arch: "amd64",
		Assets: []signing.AssetMeta{{
			Name: "winpty.dll", Size: int64(len(asset)), SHA256: hex.EncodeToString(assetSum[:]),
		}},
	}
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	selfSum := sha256.Sum256(self)
	b := &onboardManifestBinary{
		Name:            "phaethon.exe",
		SHA256:          hex.EncodeToString(selfSum[:]),
		Size:            int64(len(self)),
		MetaBase64:      base64.StdEncoding.EncodeToString(metaJSON),
		SignatureBase64: base64.StdEncoding.EncodeToString(signing.SignData(self, metaJSON, priv)),
	}
	got, err := verifyOnboardBytes(self, b, []ed25519.PublicKey{pub})
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if len(got.Assets) != 1 || got.Assets[0].Name != "winpty.dll" ||
		!strings.EqualFold(got.Assets[0].SHA256, hex.EncodeToString(assetSum[:])) {
		t.Fatalf("verified assets = %+v", got.Assets)
	}
}

func TestFetchOnboardAssets(t *testing.T) {
	data := []byte("dll-bytes")
	sum := sha256.Sum256(data)
	token := "pho_holder~abcdefghijklmnop"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/assets/winpty.dll") {
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	ok := []signing.AssetMeta{
		{Name: "winpty.dll", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))},
	}
	got, err := fetchOnboardAssets(srv.Client(), srv.URL, token, ok)
	if err != nil {
		t.Fatalf("fetch assets: %v", err)
	}
	if !bytes.Equal(got["winpty.dll"], data) {
		t.Fatal("asset content mismatch")
	}

	badSum := []signing.AssetMeta{
		{Name: "winpty.dll", SHA256: strings.Repeat("0", 64), Size: int64(len(data))},
	}
	if _, err := fetchOnboardAssets(srv.Client(), srv.URL, token, badSum); err == nil {
		t.Fatal("sha mismatch accepted")
	}

	badSize := []signing.AssetMeta{
		{Name: "winpty.dll", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)) + 1},
	}
	if _, err := fetchOnboardAssets(srv.Client(), srv.URL, token, badSize); err == nil {
		t.Fatal("size mismatch accepted")
	}

	badName := []signing.AssetMeta{
		{Name: "../evil", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))},
	}
	if _, err := fetchOnboardAssets(srv.Client(), srv.URL, token, badName); err == nil {
		t.Fatal("path traversal asset name accepted")
	}
}

func TestWriteOnboardAssets(t *testing.T) {
	dir := t.TempDir()
	if err := writeOnboardAssets(dir, map[string][]byte{"winpty.dll": []byte("x")}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "winpty.dll"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "x" {
		t.Fatalf("installed asset = %q", got)
	}
	if err := writeOnboardAssets(dir, nil); err != nil {
		t.Fatalf("nil assets: %v", err)
	}
}

func TestSafeOnboardAssetName(t *testing.T) {
	for _, name := range []string{"winpty.dll", "winpty-agent.exe"} {
		if !safeOnboardAssetName(name) {
			t.Errorf("%q rejected", name)
		}
	}
	for _, name := range []string{"", ".", "..", "a/b", `a\b`, "../evil"} {
		if safeOnboardAssetName(name) {
			t.Errorf("%q accepted", name)
		}
	}
}

// 私网 CA、无 SAN 的 mesh 入口：系统根一定不认，只有带外 --ca-sha256
// 能建立会话。验证 ca.crt 指纹不符会拒绝，指纹正确则继续到后续校验。
func TestOnboardPinsOutOfBandCA(t *testing.T) {
	ca, caKey, caPEM := testOnboardIssueCA(t)
	caSHA := sha256.Sum256(ca.Raw)
	token := "pho_n1~" + strings.Repeat("s", 32)
	mux := http.NewServeMux()
	mux.HandleFunc("/sub/"+token+"/ca.crt", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(caPEM)
	})
	mux.HandleFunc("/sub/"+token+"/manifest.json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"node_id":    "n1",
			"ca_sha256":  hex.EncodeToString(caSHA[:]),
			"expires_at": nil,
			"bundle": map[string]interface{}{
				"name":   "bundle.enc",
				"sha256": strings.Repeat("a", 64),
				"size":   16,
			},
		})
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{testOnboardIssueCert(t, ca, caKey)}}
	srv.StartTLS()
	defer srv.Close()

	// 不带指纹：系统根不认，应在 TLS 阶段失败。
	if err := performOnboard(srv.URL, token, "", t.TempDir(), true); err == nil ||
		!strings.Contains(err.Error(), "certificate") {
		t.Fatalf("system-root-only path accepted private CA entry: %v", err)
	}
	// 指纹不符：拒绝 ca.crt。
	if err := performOnboard(srv.URL, token, strings.Repeat("0", 64), t.TempDir(), true); err == nil ||
		!strings.Contains(err.Error(), "指纹") {
		t.Fatalf("wrong ca fingerprint accepted: %v", err)
	}
	// 指纹正确：TLS 通过带外锚定，失败点前移到本地二进制自证。
	err := performOnboard(srv.URL, token, hex.EncodeToString(caSHA[:]), t.TempDir(), true)
	if err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("pinned CA did not establish session: %v", err)
	}
}

func testOnboardIssueCA(t *testing.T) (*x509.Certificate, ed25519.PrivateKey, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-mesh-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, priv, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// 无 SAN、CN=nodeid：与真实 mesh 节点证书形状一致。
func testOnboardIssueCert(t *testing.T, ca *x509.Certificate, caKey ed25519.PrivateKey) tls.Certificate {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "n1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, pub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
}
