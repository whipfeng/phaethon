package admin

import (
	"encoding/base64"
	"strings"
	"testing"

	"phaethon/db"
)

func TestParseOnboardingToken(t *testing.T) {
	secret := "0123456789abcdef0123456789abcdef"
	holder, got, ok := parseOnboardingToken("pho_node1~" + secret)
	if !ok || holder != "node1" || got != secret {
		t.Fatalf("parse valid token: holder=%q secret=%q ok=%t", holder, got, ok)
	}
	for _, raw := range []string{
		"",
		"phs_node1~" + secret,
		"pho_~" + secret,
		"pho_node1~short",
		"pho_node/1~" + secret} {
		if _, _, ok := parseOnboardingToken(raw); ok {
			t.Errorf("token %q accepted", raw)
		}
	}
}

func TestNewOnboardingSecret(t *testing.T) {
	secret, prefix, err := newOnboardingSecret()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(secret)
	if err != nil || len(raw) != 32 {
		t.Fatalf("secret is not 32 random bytes: len=%d err=%v", len(raw), err)
	}
	if len(prefix) != 12 || secret[:12] != prefix {
		t.Fatalf("prefix=%q does not match secret head", prefix)
	}
	other, _, err := newOnboardingSecret()
	if err != nil {
		t.Fatal(err)
	}
	if other == secret {
		t.Fatal("secret repeated")
	}
}

// Windows PowerShell 5.1 的脚本块证书回调会在 TLS 线程上抛 "no runspace"，
// 引导脚本必须用 .NET 原生委托做 pin，否则下载必挂。
func TestOnboardingBootstrapPowerShellUsesNativePinCallback(t *testing.T) {
	script := onboardingBootstrapPowerShellScript("https://entry:39998", "pho_holder~secretsecretsecret", "aabbcc", "phaethon.exe")
	for _, want := range []string{
		"[PhaethonPin]::Download(",
		"req.ServerCertificateValidationCallback = Check;",
		"cert.GetRawCertData()",
		"--server-fingerprint $pin",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("bootstrap script missing %q", want)
		}
	}
	if strings.Contains(script, "ServerCertificateValidationCallback={") ||
		strings.Contains(script, "ServerCertificateValidationCallback = {") {
		t.Error("bootstrap script still uses a PowerShell scriptblock certificate callback")
	}
	if strings.Contains(script, "Invoke-WebRequest") {
		t.Error("bootstrap script still relies on Invoke-WebRequest for the pinned download")
	}
}

func pkg(id, version, platform, arch string, published bool) *db.PackageMeta {
	return &db.PackageMeta{ID: id, Version: version, Platform: platform, Arch: arch, Published: published}
}

func TestPickOnboardingPackage(t *testing.T) {
	pkgs := []*db.PackageMeta{
		pkg("old", "v1.0.0", "windows", "amd64", true),
		pkg("new", "v1.2.0", "windows", "amd64", true),
		pkg("mid", "v1.1.0", "windows", "amd64", true),
		pkg("unpub", "v9.9.9", "windows", "amd64", false),
		pkg("linux", "v9.0.0", "linux", "amd64", true),
		pkg("arm", "v9.0.0", "windows", "arm64", true),
	}
	if got := pickOnboardingPackage(pkgs, "windows", "amd64", ""); got == nil || got.ID != "new" {
		t.Fatalf("latest published = %+v, want new", got)
	}
	if got := pickOnboardingPackage(pkgs, "windows", "amd64", "v1.1.0"); got == nil || got.ID != "mid" {
		t.Fatalf("pinned version = %+v, want mid", got)
	}
	if got := pickOnboardingPackage(pkgs, "windows", "amd64", "v9.9.9"); got != nil {
		t.Fatalf("unpublished pinned version selected: %+v", got)
	}
	if got := pickOnboardingPackage(pkgs, "darwin", "amd64", ""); got != nil {
		t.Fatalf("mismatched platform selected: %+v", got)
	}
}

func TestOnboardingBinaryName(t *testing.T) {
	cases := map[string]string{
		"windows":  "phaethon.exe",
		"Windows":  "phaethon.exe",
		"windows7": "phaethon.exe",
		"linux":    "phaethon",
		"darwin":   "phaethon",
	}
	for osName, want := range cases {
		if got := onboardingBinaryName(osName); got != want {
			t.Errorf("onboardingBinaryName(%q) = %q, want %q", osName, got, want)
		}
	}
}
