package admin

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"phaethon/config"
	"phaethon/db"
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

func TestMain(m *testing.M) {
	code := m.Run()
	_ = os.RemoveAll("data")
	os.Exit(code)
}
