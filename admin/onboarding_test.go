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

// install.ps1/install.sh 必须是与 token/入口无关的静态脚本：信任锚来自
// out-of-band 安装命令里的 sha256，而不是脚本内嵌的 pin 或一次性数据。
func TestOnboardingInstallScriptsAreStatic(t *testing.T) {
	for name, script := range map[string]string{
		"install.ps1": onboardingInstallPowerShell,
		"install.sh":  onboardingInstallShell,
	} {
		if script == "" {
			t.Fatalf("%s is empty", name)
		}
		for _, banned := range []string{"pho_", "https://", "server-fingerprint", "ServerCertificateValidationCallback = {"} {
			if strings.Contains(script, banned) {
				t.Errorf("%s embeds %q; install scripts must stay static", name, banned)
			}
		}
	}
	if !strings.Contains(onboardingInstallPowerShell, "Get-FileHash") ||
		!strings.Contains(onboardingInstallPowerShell, "$ExeSha256") ||
		!strings.Contains(onboardingInstallPowerShell, "$CaSha256") {
		t.Error("install.ps1 must verify the downloaded binary against -ExeSha256 and pass -CaSha256")
	}
	if !strings.Contains(onboardingInstallShell, "sha256sum") ||
		!strings.Contains(onboardingInstallShell, "--exe-sha256") ||
		!strings.Contains(onboardingInstallShell, "--ca-sha256") {
		t.Error("install.sh must verify the downloaded binary against --exe-sha256 and pass --ca-sha256")
	}
}

func TestOnboardingInstallCommandEmbedsHashes(t *testing.T) {
	scriptSHA := onboardingInstallScriptSHA256("windows")
	if !validSHA256Hex(scriptSHA) {
		t.Fatalf("script sha256 = %q", scriptSHA)
	}
	if onboardingInstallScriptSHA256("linux") == scriptSHA {
		t.Fatal("windows and unix targets must use different install scripts")
	}
	binSHA := strings.Repeat("a", 64)
	caSHA := strings.Repeat("b", 64)
	ps := onboardingInstallCommand("windows", "https://entry.example", "pho_h~secretsecretsecret", scriptSHA, binSHA, caSHA)
	for _, want := range []string{"install.ps1", scriptSHA, binSHA, caSHA, "-ExeSha256", "-CaSha256"} {
		if !strings.Contains(ps, want) {
			t.Errorf("powershell command missing %q", want)
		}
	}
	sh := onboardingInstallCommand("linux", "https://entry.example", "pho_h~secretsecretsecret", scriptSHA, binSHA, caSHA)
	for _, want := range []string{"install.sh", scriptSHA, binSHA, caSHA, "--exe-sha256", "--ca-sha256"} {
		if !strings.Contains(sh, want) {
			t.Errorf("shell command missing %q", want)
		}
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
