package admin

import (
	"bytes"
	"html/template"
	"strings"
	"testing"

	"phaethon/config"
)

func adminBoolPtr(v bool) *bool { return &v }

func renderAdminTemplate(t *testing.T, page, name string, data map[string]interface{}) string {
	t.Helper()
	s := &AdminServer{}
	s.parseTemplates()
	var tmpl = s.pages.proxies
	if page == "subscriptions" || page == "publish" {
		tmpl = s.pages.subscriptions
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		t.Fatalf("render %s/%s: %v", page, name, err)
	}
	return buf.String()
}

func TestProxyRowsTemplateKeepsActions(t *testing.T) {
	html := renderAdminTemplate(t, "proxies", "proxy-rows-response", map[string]interface{}{
		"Proxies": []*config.Proxy{{
			Name: "P1", Type: "h_tunnel", Server: "example.com", Port: 443,
			URL: "https://example.com/tunnel", Password: "pw-secret", Enabled: adminBoolPtr(true),
		}},
	})
	if !strings.Contains(html, `data-name="P1"`) || !strings.Contains(html, "editProxy('P1')") ||
		!strings.Contains(html, "toggleProxyEnabled('P1'") {
		t.Fatal("proxy row lost its action controls")
	}
	if !strings.Contains(html, "proto-field") || !strings.Contains(html, "https://example.com/tunnel") {
		t.Fatal("proxy row lost protocol-specific fields (h_tunnel URL)")
	}
	if !strings.Contains(html, "proto-field-secret") || !strings.Contains(html, "proto-secret-text") ||
		!strings.Contains(html, "toggleProtoSecret(this)") {
		t.Fatal("proxy row lost the sensitive field eye toggle")
	}
	if !strings.Contains(html, `id="proxies-count"`) || !strings.Contains(html, "hx-swap-oob") {
		t.Fatal("proxy partial lost the out-of-band count")
	}
}

func TestSubscriptionTemplatesKeepActions(t *testing.T) {
	data := map[string]interface{}{
		"Subscriptions": []*config.Subscription{{
			Name: "S1", URL: "https://example.com/sub", Enabled: adminBoolPtr(true),
		}},
		"SubData": map[string]map[string]interface{}{},
	}
	section := renderAdminTemplate(t, "subscriptions", "subscription-section-response", data)
	for _, want := range []string{`data-name="S1"`, "editSub('S1')", "deleteSub('S1')", `id="subs-count"`} {
		if !strings.Contains(section, want) {
			t.Fatalf("subscription section lost %q", want)
		}
	}
	summary := renderAdminTemplate(t, "proxies", "subscription-summary-rows", data)
	if !strings.Contains(summary, `data-name="S1"`) || !strings.Contains(summary, "refreshSub('S1'") {
		t.Fatal("subscription summary rows lost their action controls")
	}
}

func TestProxyGroupsTemplateKeepsActions(t *testing.T) {
	html := renderAdminTemplate(t, "proxies", "proxy-groups-response", map[string]interface{}{
		"Groups": []*config.ProxyGroup{{Name: "G1", Type: "select", Enabled: adminBoolPtr(true)}},
		"GroupStats": map[string]map[string]interface{}{
			"G1": {"total": 0, "active": ""},
		},
	})
	if !strings.Contains(html, `data-group="G1"`) || !strings.Contains(html, "editGroup('G1')") {
		t.Fatal("group card lost its action controls")
	}
	if !strings.Contains(html, `id="groups-count"`) || !strings.Contains(html, "hx-swap-oob") {
		t.Fatal("group partial lost the out-of-band count")
	}
}

func TestInitialListTemplatesRender(t *testing.T) {
	s := &AdminServer{}
	s.parseTemplates()
	cases := []struct {
		page string
		tmpl *template.Template
		want string
	}{
		{"rules", s.pages.rules, `id="rules-tbody"`},
		{"proxies", s.pages.proxies, `id="proxy-table"`},
		{"subscriptions", s.pages.subscriptions, `id="sub-section"`},
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		data := map[string]interface{}{
			"Title":          tc.page,
			"Rules":          []interface{}{},
			"Proxies":        []interface{}{},
			"ProxySummaries": []interface{}{},
			"Groups":         []interface{}{},
			"GroupStats":     map[string]map[string]interface{}{},
			"Subscriptions":  []interface{}{},
			"SubData":        map[string]map[string]interface{}{},
		}
		if err := tc.tmpl.ExecuteTemplate(&buf, "content", data); err != nil {
			t.Fatalf("render initial %s: %v", tc.page, err)
		}
		if !strings.Contains(buf.String(), tc.want) {
			t.Fatalf("initial %s lost %s", tc.page, tc.want)
		}
	}
}

func TestPublishSectionTemplateKeepsActions(t *testing.T) {
	html := renderAdminTemplate(t, "publish", "publish-section-response", map[string]interface{}{
		"Rows": []publishRowView{{
			Name: "P1", Enabled: true, Prefix: "phs_vm~abc", Holder: "vm",
			EntryCount: 2, LastUsed: "-", CreatedAt: "2026-12-29 12:00",
		}},
	})
	for _, want := range []string{
		`data-name="P1"`, `data-label="Status"`, `data-label="Actions"`,
		"togglePublishExpand('P1')", "editPublish('P1')", "togglePublish('P1', this.checked)",
		`id="publish-count"`, "hx-swap-oob",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("publish section lost %q", want)
		}
	}
}
