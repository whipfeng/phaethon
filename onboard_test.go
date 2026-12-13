package main

import (
	"archive/zip"
	"bytes"
	"crypto/aes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	pin := sha256.Sum256(srv.Certificate().Raw)
	token := "pho_ylaio~" + strings.Repeat("k", 32)
	err := performOnboard(srv.URL, token, hex.EncodeToString(pin[:]), t.TempDir(), true)
	if err == nil {
		t.Fatal("expected failure after manifest")
	}
	if strings.Contains(err.Error(), "不一致") {
		t.Fatalf("holder/target still conflated: %v", err)
	}
	if !strings.Contains(err.Error(), "入网包") {
		t.Fatalf("did not proceed past manifest: %v", err)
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
