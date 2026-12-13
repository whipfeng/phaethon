package signing

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func assetMetaFor(name string, data []byte) AssetMeta {
	sum := sha256.Sum256(data)
	return AssetMeta{Name: name, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
}

func signMeta(t *testing.T, binary []byte, meta PackageMeta, priv ed25519.PrivateKey) []byte {
	t.Helper()
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return SignData(binary, metaJSON, priv)
}

// writeRawPkg builds a package directly so tests can inject entries that the
// normal CreatePkg path refuses to write.
func writeRawPkg(t *testing.T, path string, binary []byte, meta PackageMeta, sig []byte, entries map[string][]byte) {
	t.Helper()
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	writeEntry := func(name string, data []byte) {
		ew, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ew.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	writeEntry("binary", binary)
	writeEntry("meta.json", metaJSON)
	writeEntry("signature", []byte(base64.StdEncoding.EncodeToString(sig)))
	for name, data := range entries {
		writeEntry(name, data)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestVerifyPkgWithKeysRotation：签名用旧 key、验签信任集含旧+新 key 时通过；
// 只信任新 key 时必须拒绝。
func TestVerifyPkgWithKeysRotation(t *testing.T) {
	pubOld, privOld := GenerateTestKeyPair()
	pubNext, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("gen next key: %v", err)
	}
	binary := []byte("binary-bytes")
	meta := PackageMeta{Version: "v-test", Platform: "linux", Arch: "amd64"}
	sig := signMeta(t, binary, meta, privOld)
	pkgPath := filepath.Join(t.TempDir(), "rotate.pkg")
	if err := CreatePkg(pkgPath, binary, meta, sig); err != nil {
		t.Fatalf("CreatePkg: %v", err)
	}
	if _, err := VerifyPkgWithKeys(pkgPath, []ed25519.PublicKey{pubNext, pubOld}); err != nil {
		t.Fatalf("rotation key set: %v", err)
	}
	if _, err := VerifyPkgWithKeys(pkgPath, []ed25519.PublicKey{pubNext}); err == nil {
		t.Fatal("must reject when only the next key is trusted")
	}
	if _, err := VerifyPkgMetaWithKeys(pkgPath, []ed25519.PublicKey{pubOld}); err != nil {
		t.Fatalf("meta verify with old key: %v", err)
	}
}

func TestCreatePkgWithAssetsRoundTrip(t *testing.T) {
	pub, priv := GenerateTestKeyPair()
	binary := []byte("binary-bytes")
	dll := []byte("dll-bytes")
	agent := []byte("agent-bytes")
	meta := PackageMeta{
		Version:  "v-test",
		Platform: "windows",
		Arch:     "amd64",
		Assets:   []AssetMeta{assetMetaFor("winpty.dll", dll), assetMetaFor("winpty-agent.exe", agent)},
	}
	sig := signMeta(t, binary, meta, priv)
	pkgPath := filepath.Join(t.TempDir(), "a.pkg")
	assets := map[string][]byte{"winpty.dll": dll, "winpty-agent.exe": agent}
	if err := CreatePkgWithAssets(pkgPath, binary, meta, sig, assets); err != nil {
		t.Fatalf("CreatePkgWithAssets: %v", err)
	}

	contents, err := VerifyPkg(pkgPath, pub)
	if err != nil {
		t.Fatalf("VerifyPkg: %v", err)
	}
	if string(contents.Assets["winpty.dll"]) != string(dll) || string(contents.Assets["winpty-agent.exe"]) != string(agent) {
		t.Fatalf("asset contents not preserved: %+v", contents.Assets)
	}
	if len(contents.Meta.Assets) != 2 {
		t.Fatalf("meta assets = %d, want 2", len(contents.Meta.Assets))
	}

	metaOnly, err := VerifyPkgMeta(pkgPath, pub)
	if err != nil {
		t.Fatalf("VerifyPkgMeta: %v", err)
	}
	if len(metaOnly.Assets) != 2 {
		t.Fatalf("VerifyPkgMeta assets = %d, want 2", len(metaOnly.Assets))
	}

	raw, err := os.ReadFile(pkgPath)
	if err != nil {
		t.Fatal(err)
	}
	fromMem, err := VerifyPkgBytes(raw, pub)
	if err != nil {
		t.Fatalf("VerifyPkgBytes: %v", err)
	}
	if string(fromMem.Assets["winpty-agent.exe"]) != string(agent) {
		t.Fatal("VerifyPkgBytes lost asset contents")
	}
}

func TestVerifyRejectsUndeclaredAsset(t *testing.T) {
	pub, priv := GenerateTestKeyPair()
	binary := []byte("binary-bytes")
	meta := PackageMeta{Version: "v-test", Platform: "windows", Arch: "amd64"}
	sig := signMeta(t, binary, meta, priv)
	pkgPath := filepath.Join(t.TempDir(), "a.pkg")
	writeRawPkg(t, pkgPath, binary, meta, sig, map[string][]byte{"assets/winpty.dll": []byte("x")})

	if _, err := VerifyPkg(pkgPath, pub); err == nil {
		t.Fatal("expected undeclared asset to be rejected")
	}
	if _, err := VerifyPkgMeta(pkgPath, pub); err == nil {
		t.Fatal("expected VerifyPkgMeta to reject undeclared asset")
	}
}

func TestVerifyRejectsMissingAsset(t *testing.T) {
	pub, priv := GenerateTestKeyPair()
	binary := []byte("binary-bytes")
	dll := []byte("dll-bytes")
	meta := PackageMeta{
		Version:  "v-test",
		Platform: "windows",
		Arch:     "amd64",
		Assets:   []AssetMeta{assetMetaFor("winpty.dll", dll)},
	}
	sig := signMeta(t, binary, meta, priv)
	pkgPath := filepath.Join(t.TempDir(), "a.pkg")
	writeRawPkg(t, pkgPath, binary, meta, sig, nil)

	if _, err := VerifyPkg(pkgPath, pub); err == nil {
		t.Fatal("expected missing asset to be rejected")
	}
}

func TestVerifyRejectsTamperedAsset(t *testing.T) {
	pub, priv := GenerateTestKeyPair()
	binary := []byte("binary-bytes")
	dll := []byte("dll-bytes")
	meta := PackageMeta{
		Version:  "v-test",
		Platform: "windows",
		Arch:     "amd64",
		Assets:   []AssetMeta{assetMetaFor("winpty.dll", dll)},
	}
	sig := signMeta(t, binary, meta, priv)
	pkgPath := filepath.Join(t.TempDir(), "a.pkg")
	writeRawPkg(t, pkgPath, binary, meta, sig, map[string][]byte{"assets/winpty.dll": []byte("evil")})

	if _, err := VerifyPkg(pkgPath, pub); err == nil {
		t.Fatal("expected tampered asset to be rejected")
	}
}

func TestVerifyRejectsNonWhitelistedAssetEntry(t *testing.T) {
	pub, priv := GenerateTestKeyPair()
	binary := []byte("binary-bytes")
	meta := PackageMeta{Version: "v-test", Platform: "windows", Arch: "amd64"}
	sig := signMeta(t, binary, meta, priv)
	pkgPath := filepath.Join(t.TempDir(), "a.pkg")
	writeRawPkg(t, pkgPath, binary, meta, sig, map[string][]byte{"assets/evil.exe": []byte("x")})

	if _, err := VerifyPkg(pkgPath, pub); err == nil {
		t.Fatal("expected non-whitelisted asset to be rejected")
	}
}

func TestVerifyRejectsAssetTraversal(t *testing.T) {
	pub, priv := GenerateTestKeyPair()
	binary := []byte("binary-bytes")
	meta := PackageMeta{Version: "v-test", Platform: "windows", Arch: "amd64"}
	sig := signMeta(t, binary, meta, priv)
	pkgPath := filepath.Join(t.TempDir(), "a.pkg")
	writeRawPkg(t, pkgPath, binary, meta, sig, map[string][]byte{"assets/../winpty.dll": []byte("x")})

	if _, err := VerifyPkg(pkgPath, pub); err == nil {
		t.Fatal("expected traversal asset path to be rejected")
	}
}

func TestCreatePkgRejectsOversizedAsset(t *testing.T) {
	_, priv := GenerateTestKeyPair()
	binary := []byte("binary-bytes")
	meta := PackageMeta{
		Version:  "v-test",
		Platform: "windows",
		Arch:     "amd64",
		Assets:   []AssetMeta{{Name: "winpty.dll", Size: maxAssetSize + 1, SHA256: "deadbeef"}},
	}
	sig := signMeta(t, binary, meta, priv)
	err := CreatePkgWithAssets(filepath.Join(t.TempDir(), "a.pkg"), binary, meta, sig, map[string][]byte{"winpty.dll": []byte("x")})
	if err == nil {
		t.Fatal("expected oversized asset to be rejected")
	}
}

func TestCreatePkgRejectsNonWhitelistedAsset(t *testing.T) {
	_, priv := GenerateTestKeyPair()
	binary := []byte("binary-bytes")
	data := []byte("x")
	meta := PackageMeta{
		Version:  "v-test",
		Platform: "windows",
		Arch:     "amd64",
		Assets:   []AssetMeta{assetMetaFor("evil.exe", data)},
	}
	sig := signMeta(t, binary, meta, priv)
	err := CreatePkgWithAssets(filepath.Join(t.TempDir(), "a.pkg"), binary, meta, sig, map[string][]byte{"evil.exe": data})
	if err == nil {
		t.Fatal("expected non-whitelisted asset name to be rejected")
	}
}

func TestCreatePkgWithoutAssetsStillVerifies(t *testing.T) {
	pub, priv := GenerateTestKeyPair()
	binary := []byte("binary-bytes")
	meta := PackageMeta{Version: "v-test", Platform: "linux", Arch: "amd64"}
	sig := signMeta(t, binary, meta, priv)
	pkgPath := filepath.Join(t.TempDir(), "a.pkg")
	if err := CreatePkg(pkgPath, binary, meta, sig); err != nil {
		t.Fatalf("CreatePkg: %v", err)
	}
	contents, err := VerifyPkg(pkgPath, pub)
	if err != nil {
		t.Fatalf("VerifyPkg: %v", err)
	}
	if len(contents.Assets) != 0 {
		t.Fatalf("assets = %d, want 0", len(contents.Assets))
	}
}

// TestVerifyPkgMetaInfoWithKeys 校验流式元信息：二进制摘要/大小、原始 meta
// 与签名都必须与 pkg 内一致，供 /sub 清单自证使用。
func TestVerifyPkgMetaInfoWithKeys(t *testing.T) {
	pub, priv := GenerateTestKeyPair()
	binary := []byte("binary-bytes")
	dll := []byte("dll-bytes")
	meta := PackageMeta{
		Version:  "v-test",
		Platform: "windows",
		Arch:     "amd64",
		Assets:   []AssetMeta{assetMetaFor("winpty.dll", dll)},
	}
	sig := signMeta(t, binary, meta, priv)
	pkgPath := filepath.Join(t.TempDir(), "a.pkg")
	if err := CreatePkgWithAssets(pkgPath, binary, meta, sig, map[string][]byte{"winpty.dll": dll}); err != nil {
		t.Fatalf("CreatePkgWithAssets: %v", err)
	}

	info, err := VerifyPkgMetaInfoWithKeys(pkgPath, []ed25519.PublicKey{pub})
	if err != nil {
		t.Fatalf("VerifyPkgMetaInfoWithKeys: %v", err)
	}
	sum := sha256.Sum256(binary)
	if info.BinarySHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("binary sha = %s", info.BinarySHA256)
	}
	if info.BinarySize != int64(len(binary)) {
		t.Fatalf("binary size = %d, want %d", info.BinarySize, len(binary))
	}
	if !bytes.Equal(info.Signature, sig) {
		t.Fatal("signature not preserved")
	}
	var gotMeta PackageMeta
	if err := json.Unmarshal(info.MetaRaw, &gotMeta); err != nil {
		t.Fatalf("MetaRaw not valid json: %v", err)
	}
	if gotMeta.Version != meta.Version || len(gotMeta.Assets) != 1 {
		t.Fatalf("MetaRaw content = %+v", gotMeta)
	}
	// 客户端会用自身可执行文件字节 + MetaRaw 重算签名，这里必须能验过。
	hasher := sha256.New()
	hasher.Write(binary)
	hasher.Write(info.MetaRaw)
	if !ed25519.Verify(pub, hasher.Sum(nil), info.Signature) {
		t.Fatal("signature does not cover binary + MetaRaw")
	}
}

func TestOpenPkgMember(t *testing.T) {
	_, priv := GenerateTestKeyPair()
	binary := []byte("binary-bytes")
	dll := []byte("dll-bytes")
	meta := PackageMeta{
		Version:  "v-test",
		Platform: "windows",
		Arch:     "amd64",
		Assets:   []AssetMeta{assetMetaFor("winpty.dll", dll)},
	}
	sig := signMeta(t, binary, meta, priv)
	pkgPath := filepath.Join(t.TempDir(), "a.pkg")
	if err := CreatePkgWithAssets(pkgPath, binary, meta, sig, map[string][]byte{"winpty.dll": dll}); err != nil {
		t.Fatalf("CreatePkgWithAssets: %v", err)
	}

	cases := []struct {
		member string
		want   []byte
	}{
		{"binary", binary},
		{"assets/winpty.dll", dll},
	}
	for _, c := range cases {
		r, err := OpenPkgMember(pkgPath, c.member)
		if err != nil {
			t.Fatalf("open %s: %v", c.member, err)
		}
		got, err := io.ReadAll(r)
		if cerr := r.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			t.Fatalf("read %s: %v", c.member, err)
		}
		if !bytes.Equal(got, c.want) {
			t.Fatalf("%s content mismatch", c.member)
		}
		if r.Size != int64(len(c.want)) {
			t.Fatalf("%s size = %d, want %d", c.member, r.Size, len(c.want))
		}
	}

	for _, name := range []string{"meta.json", "assets/evil.exe", "assets/../winpty.dll"} {
		if _, err := OpenPkgMember(pkgPath, name); err == nil {
			t.Errorf("member %q accepted", name)
		}
	}
}

func TestOpenPkgMemberRejectsTraversalPackage(t *testing.T) {
	_, priv := GenerateTestKeyPair()
	binary := []byte("binary-bytes")
	meta := PackageMeta{Version: "v-test", Platform: "windows", Arch: "amd64"}
	sig := signMeta(t, binary, meta, priv)
	pkgPath := filepath.Join(t.TempDir(), "a.pkg")
	writeRawPkg(t, pkgPath, binary, meta, sig, map[string][]byte{"assets/../winpty.dll": []byte("x")})
	// 请求走查路径穿越条目时必须在命中前被 classifyPkgEntry 拒绝。
	if _, err := OpenPkgMember(pkgPath, "assets/../winpty.dll"); err == nil {
		t.Fatal("traversal member name must be rejected")
	}
}

func TestAllowedAsset(t *testing.T) {
	for _, name := range []string{"winpty.dll", "winpty-agent.exe"} {
		if !AllowedAsset(name) {
			t.Errorf("%q should be allowed", name)
		}
	}
	for _, name := range []string{"", "evil.exe", "../winpty.dll", "assets/winpty.dll"} {
		if AllowedAsset(name) {
			t.Errorf("%q should not be allowed", name)
		}
	}
}
