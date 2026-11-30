package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"phaethon/config"
	"phaethon/db"
	"phaethon/pkg/signing"
)

// 回归（2026-11-30 QG 事故）：apiGroups POST 曾用 make(0,len)+copy 拷贝成员，
// 零长度切片使 copy 成为 no-op，控制台每次保存代理组都会清空全部手动成员。
// 本测试走真实 handler，锁定"保存后成员必须完整落库"。
func TestGroupSaveKeepsManualMembers(t *testing.T) {
	dir := t.TempDir()
	if err := db.Init(dir + "/test.db"); err != nil {
		t.Fatal(err)
	}

	p := &config.Proxy{Name: "proxy-a", Type: "H_TUNNEL", Enabled: boolPtr(true)}
	if err := db.PutProxy(p); err != nil {
		t.Fatal(err)
	}
	if err := db.PutProxyGroup(&config.ProxyGroup{
		Name: "Company", Type: "select", Enabled: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}

	s := NewAdminServer(&config.AdminConfig{Enabled: true})
	body := `{"name":"Company","type":"select","proxies":["proxy-a"],"enabled":true}`
	req := httptest.NewRequest(http.MethodPost, "/api/groups", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.apiGroups(rec, req)

	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("save status = %d, body=%s", rec.Code, rec.Body.String())
	}

	g, err := db.GetProxyGroup("Company")
	if err != nil || g == nil {
		t.Fatalf("load group: %v", err)
	}
	if len(g.ManualProxies) != 1 || g.ManualProxies[0] != "proxy-a" {
		t.Fatalf("ManualProxies after save = %v, want [proxy-a] (save wiped members)", g.ManualProxies)
	}

	// active-member 选择（2026-11-30 第二个症状：GetProxyGroup 无 resolver 时
	// GetMembers 恒空，任何成员都报 "member not found in group"）
	req2 := httptest.NewRequest(http.MethodPost, "/api/groups/Company/active-member",
		strings.NewReader(`{"name":"proxy-a","source":"manual"}`))
	rec2 := httptest.NewRecorder()
	s.apiGroupActions(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("active-member status = %d, body=%s", rec2.Code, rec2.Body.String())
	}
}

func boolPtr(b bool) *bool { return &b }

// 回归：P1 预检投票（validate-activate）——在位/验签/平台匹配/防降级。
func TestValidateActivateVotes(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := db.Init(dir + "/test.db"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll("data/packages", 0755); err != nil {
		t.Fatal(err)
	}

	_, priv := signing.GenerateTestKeyPair()
	makePkg := func(fname, version, platform, arch string) {
		t.Helper()
		binary := []byte("fake-binary-" + fname)
		meta := signing.PackageMeta{Version: version, Platform: platform, Arch: arch}
		metaJSON, err := json.MarshalIndent(meta, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		sig := signing.SignData(binary, metaJSON, priv)
		if err := signing.CreatePkg(filepath.Join("data/packages", fname+".pkg"), binary, meta, sig); err != nil {
			t.Fatal(err)
		}
		// handler 经 listPackages（DB 元数据）寻址，须同步落库
		if err := db.PutPackage(&db.PackageMeta{ID: fname, Version: version, Platform: platform, Arch: arch, SignatureValid: true}); err != nil {
			t.Fatal(err)
		}
	}
	makePkg("newer", "v0.8.3-150", "linux", "amd64")
	makePkg("darwin", "v0.8.3-150", "darwin", "amd64")
	makePkg("older", "v0.8.3-100", "linux", "amd64")

	s := NewAdminServer(&config.AdminConfig{Enabled: true})
	s.GetPlatform = func() string { return "linux" }
	s.GetArch = func() string { return "amd64" }
	s.GetCurrentVersion = func() string { return "v0.8.3-147" }

	vote := func(version, platform, arch string) (bool, string) {
		req := httptest.NewRequest(http.MethodPost, "/api/packages/validate-activate",
			strings.NewReader(fmt.Sprintf(`{"version":%q,"platform":%q,"arch":%q}`, version, platform, arch)))
		rec := httptest.NewRecorder()
		s.apiPackageValidateActivate(rec, req)
		var vr struct {
			OK      bool   `json:"ok"`
			Reason  string `json:"reason"`
			LocalID string `json:"local_id"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&vr); err != nil {
			t.Fatalf("decode vote response: %v (body=%s)", err, rec.Body.String())
		}
		return vr.OK, vr.Reason
	}

	if ok, reason := vote("v0.8.3-150", "linux", "amd64"); !ok {
		t.Fatalf("valid newer package rejected: %s", reason)
	} else {
		t.Logf("ok vote recorded (local_id lookup via listPackages)")
	}
	if ok, reason := vote("v0.8.3-150", "darwin", "amd64"); ok {
		t.Fatalf("platform mismatch accepted: %s", reason)
	}
	if ok, reason := vote("v0.8.3-100", "linux", "amd64"); ok {
		t.Fatalf("downgrade accepted: %s", reason)
	}
	if ok, reason := vote("v0.8.3-999", "linux", "amd64"); ok {
		t.Fatalf("missing package accepted: %s", reason)
	} else if !strings.Contains(reason, "missing") {
		t.Fatalf("unexpected missing-package reason: %s", reason)
	}
}

func TestMain(m *testing.M) {
	code := m.Run()
	_ = os.RemoveAll("data")
	os.Exit(code)
}
