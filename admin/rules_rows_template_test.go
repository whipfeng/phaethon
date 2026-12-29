package admin

import (
	"bytes"
	"strings"
	"testing"
)

type rulesRowFixture struct {
	ID   int
	Rule string
}

func renderRulesTemplate(t *testing.T, name string, rules []rulesRowFixture) string {
	t.Helper()
	s := &AdminServer{}
	s.parseTemplates()
	var buf bytes.Buffer
	if err := s.pages.rules.ExecuteTemplate(&buf, name, map[string]interface{}{"Rules": rules}); err != nil {
		t.Fatalf("render %s: %v", name, err)
	}
	return buf.String()
}

func TestRulesRowsTemplateKeepsOneClickRouteButtons(t *testing.T) {
	html := renderRulesTemplate(t, "rules-rows", []rulesRowFixture{
		{ID: 1, Rule: "DOMAIN-SUFFIX,example.com,DIRECT"},
		{ID: 2, Rule: "IP-CIDR,10.0.0.0/8,DIRECT"},
		{ID: 3, Rule: "MATCH,DIRECT"},
	})

	if !strings.Contains(html, `data-rule="DOMAIN-SUFFIX,example.com,DIRECT"`) {
		t.Fatal("DOMAIN-SUFFIX row lost data-rule")
	}
	if !strings.Contains(html, "publishRuleDomainRoute(") || !strings.Contains(html, "→ 本节点域名通告") {
		t.Fatal("DOMAIN-SUFFIX row lost the one-click domain route button")
	}
	if !strings.Contains(html, "publishRulePrefixRoute(") || !strings.Contains(html, "→ 本节点前缀通告") {
		t.Fatal("IP-CIDR row lost the one-click prefix route button")
	}
	if strings.Contains(html, "publishRuleDomainRoute( 3 ") || strings.Contains(html, "publishRulePrefixRoute( 3 ") ||
		strings.Contains(html, "publishRuleDomainRoute(3)") || strings.Contains(html, "publishRulePrefixRoute(3)") {
		t.Fatal("MATCH row must not render route buttons")
	}
}

func TestRulesRowsResponseCarriesCountOOB(t *testing.T) {
	html := renderRulesTemplate(t, "rules-rows-response", []rulesRowFixture{
		{ID: 1, Rule: "DOMAIN-SUFFIX,example.com,DIRECT"},
	})
	if !strings.Contains(html, `id="rules-count"`) || !strings.Contains(html, `hx-swap-oob="innerHTML"`) {
		t.Fatal("partial response lost the out-of-band rules count")
	}
	if !strings.Contains(html, "(1)") {
		t.Fatal("partial response lost the rule count")
	}
}
