package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"phaethon/config"
	"phaethon/db"
)

func initPublishTestDB(t *testing.T) {
	t.Helper()
	if err := db.Init(filepath.Join(t.TempDir(), "publish-test.db")); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
}

func putPublishToken(t *testing.T, secret string, enabled bool, expiresAt *time.Time) {
	t.Helper()
	if err := db.PutPublishToken(&config.PublishToken{
		ID: db.HashAPIKey(secret), Name: secret, Prefix: secret[:12],
		Enabled: enabled, ExpiresAt: expiresAt, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("put publish token: %v", err)
	}
}

func TestHandlePublishSubFailuresLookIdentical(t *testing.T) {
	initPublishTestDB(t)
	past := time.Now().Add(-time.Minute)
	putPublishToken(t, "phs_unknown0000", true, nil)
	putPublishToken(t, "phs_disabled00", false, nil)
	putPublishToken(t, "phs_expired000", true, &past)
	putPublishToken(t, "phs_valid00000", true, nil)

	s := &AdminServer{}
	do := func(path, method string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handlePublishSub(rec, httptest.NewRequest(method, path, nil))
		return rec
	}

	for _, secret := range []string{"phs_doesnotexist", "phs_disabled00", "phs_expired000"} {
		if rec := do("/sub/"+secret, http.MethodGet); rec.Code != http.StatusNotFound {
			t.Fatalf("%s: status %d, want 404", secret, rec.Code)
		}
	}
	if rec := do("/sub/phk_admin_token", http.MethodGet); rec.Code != http.StatusNotFound {
		t.Fatalf("admin token must not authenticate: status %d, want 404", rec.Code)
	}
	if rec := do("/sub/"+"phs_valid00000", http.MethodPost); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: status %d, want 405", rec.Code)
	}

	rec := do("/sub/"+"phs_valid00000", http.MethodGet)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid token: status %d body %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/yaml") {
		t.Fatalf("content type = %q", ct)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("cache-control = %q", rec.Header().Get("Cache-Control"))
	}
	if strings.TrimSpace(rec.Body.String()) != "proxies: []" {
		t.Fatalf("body = %q", rec.Body.String())
	}

	// A successful fetch records last-used once.
	tok, err := db.FindPublishTokenBySecret("phs_valid00000")
	if err != nil || tok == nil || tok.LastUsedAt == nil {
		t.Fatalf("last_used_at not recorded: %+v err=%v", tok, err)
	}
}

func TestHandlePublishSubRateLimit(t *testing.T) {
	initPublishTestDB(t)
	secret := "phs_ratelimit00"
	putPublishToken(t, secret, true, nil)

	s := &AdminServer{}
	do := func() int {
		rec := httptest.NewRecorder()
		s.handlePublishSub(rec, httptest.NewRequest(http.MethodGet, "/sub/"+secret, nil))
		return rec.Code
	}
	for i := 0; i < publishRateLimit; i++ {
		if code := do(); code != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i+1, code)
		}
	}
	if code := do(); code != http.StatusTooManyRequests {
		t.Fatalf("over limit: status %d, want 429", code)
	}
}

func TestParsePublishTokenHolder(t *testing.T) {
	cases := []struct {
		raw    string
		holder string
		ok     bool
	}{
		{"phs_legacy0123456789", "", true},
		{"phs_ylaio~0123456789abcdef", "ylaio", true},
		{"phs_node.a-b_1~0123456789abcdef", "node.a-b_1", true},
		{"phs_~0123456789abcdef", "", false},
		{"phs_bad/node~0123456789abcdef", "", false},
		{"phs_ylaio~short", "", false},
		{"pho_ylaio~0123456789abcdef", "", false},
	}
	for _, c := range cases {
		holder, ok := parsePublishTokenHolder(c.raw)
		if holder != c.holder || ok != c.ok {
			t.Fatalf("%q: got (%q,%v), want (%q,%v)", c.raw, holder, ok, c.holder, c.ok)
		}
	}
}

func TestNewPublishSecretEmbedsHolder(t *testing.T) {
	secret, prefix, err := newPublishSecret("ylaio")
	if err != nil {
		t.Fatalf("new secret: %v", err)
	}
	holder, ok := parsePublishTokenHolder(secret)
	if !ok || holder != "ylaio" {
		t.Fatalf("holder = %q ok=%v", holder, ok)
	}
	if !strings.HasPrefix(secret, "phs_ylaio~") {
		t.Fatalf("secret = %q", secret)
	}
	if prefix == "" || !strings.HasPrefix(secret, prefix) {
		t.Fatalf("prefix %q not a prefix of %q", prefix, secret)
	}

	legacy, _, err := newPublishSecret("")
	if err != nil {
		t.Fatalf("new legacy secret: %v", err)
	}
	if holder, ok := parsePublishTokenHolder(legacy); !ok || holder != "" {
		t.Fatalf("legacy holder = %q ok=%v", holder, ok)
	}
}

func TestHandlePublishSubNonHolderIsProxyOnly(t *testing.T) {
	initPublishTestDB(t)
	// The token exists on this node, but its holder segment names another node:
	// an entry must never serve another holder's token locally.
	secret := "phs_ylaio~0123456789abcdef"
	putPublishToken(t, secret, true, nil)

	s := &AdminServer{selfNodeID: "entry"}
	rec := httptest.NewRecorder()
	s.handlePublishSub(rec, httptest.NewRequest(http.MethodGet, "/sub/"+secret, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("non-holder without mesh: status %d, want 404", rec.Code)
	}
}

func TestSubscriptionNodeOptionsPatchAndClear(t *testing.T) {
	initPublishTestDB(t)
	if err := db.PutSubscription(&config.Subscription{Name: "s", URL: "https://example.com/sub"}); err != nil {
		t.Fatalf("put subscription: %v", err)
	}
	if err := db.PutSubscriptionNodes("s", map[string]*config.Proxy{
		"a/b": {Name: "a/b", Type: "trojan", Server: "1.1.1.1", Port: 443},
	}); err != nil {
		t.Fatalf("put nodes: %v", err)
	}

	s := &AdminServer{}
	patch := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPatch,
			"/api/subscriptions/s/nodes/a%2Fb/options", strings.NewReader(body))
		s.apiSubscriptionActions(rec, req)
		return rec
	}

	rec := patch(`{"p2p":true,"udp":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: status %d body %s", rec.Code, rec.Body.String())
	}
	sub, err := db.GetSubscription("s")
	if err != nil || sub == nil {
		t.Fatalf("load subscription: %v", err)
	}
	ov, ok := sub.Overrides["a/b"]
	if !ok || ov.P2P == nil || !*ov.P2P || ov.UDP == nil || *ov.UDP {
		t.Fatalf("overrides not stored: %+v", sub.Overrides)
	}

	rec = patch(`{"p2p":null,"p2p-udp":null,"v2":null,"udp":null}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear: status %d body %s", rec.Code, rec.Body.String())
	}
	sub, err = db.GetSubscription("s")
	if err != nil || sub == nil {
		t.Fatalf("reload subscription: %v", err)
	}
	if len(sub.Overrides) != 0 {
		t.Fatalf("all-nil patch must clear overrides: %+v", sub.Overrides)
	}

	rec = patch(`{"nope":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown option: status %d, want 400", rec.Code)
	}
}

func TestPublishDetailAndPreviewAPI(t *testing.T) {
	initPublishTestDB(t)
	if err := db.PutMapping(&config.Mapping{
		Name: "M1", Type: "trojan", Port: 443, Password: "pw",
	}); err != nil {
		t.Fatalf("put mapping: %v", err)
	}
	tok := &config.PublishToken{
		ID: "hash-p1", Name: "p1", Enabled: true, Prefix: "phs_vm~abc",
		Entries: []config.PublishEntry{
			{Name: "node-a", SourceKind: config.PublishSourceMapping, SourceRef: "M1", P2P: true, SkipCertVerify: true},
			{Name: "missing-node", SourceKind: config.PublishSourceMapping, SourceRef: "NOPE"},
		},
	}
	if err := db.PutPublishToken(tok); err != nil {
		t.Fatalf("put publish token: %v", err)
	}
	s := &AdminServer{}

	// Detail endpoint returns the token record including entries.
	rec := httptest.NewRecorder()
	s.apiPublishTokenItem(rec, httptest.NewRequest(http.MethodGet, "/api/publish-tokens/p1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d body=%s", rec.Code, rec.Body.String())
	}
	var got config.PublishToken
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if got.Name != "p1" || len(got.Entries) != 2 || got.Holder != "" {
		t.Fatalf("detail record = %+v", got)
	}

	// Preview renders the live sources and reports skipped entries.
	rec = httptest.NewRecorder()
	s.apiPublishTokenItem(rec, httptest.NewRequest(http.MethodGet, "/api/publish-tokens/p1/preview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status = %d body=%s", rec.Code, rec.Body.String())
	}
	var prev struct {
		YAML     string   `json:"yaml"`
		Skipped  []string `json:"skipped"`
		Total    int      `json:"total"`
		Rendered int      `json:"rendered"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &prev); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if prev.Total != 2 || prev.Rendered != 1 {
		t.Fatalf("preview counts total=%d rendered=%d, want 2/1", prev.Total, prev.Rendered)
	}
	if len(prev.Skipped) != 1 || prev.Skipped[0] != "missing-node" {
		t.Fatalf("preview skipped = %v, want [missing-node]", prev.Skipped)
	}
	if !strings.Contains(prev.YAML, "node-a") || !strings.Contains(prev.YAML, "skip-cert-verify: true") {
		t.Fatalf("preview yaml missing rendered node/flag:\n%s", prev.YAML)
	}
	var raw struct {
		Nodes []struct {
			Name   string       `json:"name"`
			Type   string       `json:"type"`
			Fields []proxyField `json:"fields"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode preview nodes: %v", err)
	}
	if len(raw.Nodes) != 1 || raw.Nodes[0].Name != "node-a" || raw.Nodes[0].Type != "trojan" {
		t.Fatalf("preview nodes = %+v", raw.Nodes)
	}
}

func TestEditSubscriptionPreservesDNSAndOverrides(t *testing.T) {
	initPublishTestDB(t)
	p2pOn := true
	if err := db.PutSubscription(&config.Subscription{
		Name: "s1", URL: "https://example.com/sub", UserAgent: "ua/1",
		DNS:       &config.ClashDNS{ProxyServerNameserver: []string{"https://doh.example/dns-query"}},
		Overrides: map[string]config.LinkOverride{"H1": {P2P: &p2pOn}},
	}); err != nil {
		t.Fatalf("put sub: %v", err)
	}
	if err := db.PutSubscriptionNodes("s1", map[string]*config.Proxy{
		"H1": {Name: "H1", Type: config.ProxyH_TUNNEL, Server: "h.example", Port: 443},
	}); err != nil {
		t.Fatalf("put nodes: %v", err)
	}

	s := &AdminServer{}
	body := `{"name":"s1","url":"https://example.com/sub","interval":7200,"user-agent":"ua/2"}`
	rec := httptest.NewRecorder()
	s.apiSubscriptions(rec, httptest.NewRequest(http.MethodPost, "/api/subscriptions", strings.NewReader(body)))
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("save status = %d body=%s", rec.Code, rec.Body.String())
	}

	got, err := db.GetSubscription("s1")
	if err != nil || got == nil {
		t.Fatalf("reload subscription: %v", err)
	}
	if got.DNS == nil || len(got.DNS.ProxyServerNameserver) != 1 || got.DNS.ProxyServerNameserver[0] != "https://doh.example/dns-query" {
		t.Fatalf("editing subscription dropped DNS: %+v", got.DNS)
	}
	ov, ok := got.Overrides["H1"]
	if !ok || ov.P2P == nil || !*ov.P2P {
		t.Fatalf("editing subscription dropped overrides: %+v", got.Overrides)
	}
	if got.UserAgent != "ua/2" {
		t.Fatalf("user-agent = %q, want ua/2", got.UserAgent)
	}
}

func TestSubscriptionsPageRendersBothSections(t *testing.T) {
	initPublishTestDB(t)
	if err := db.PutSubscription(&config.Subscription{Name: "S1", URL: "https://example.com/sub"}); err != nil {
		t.Fatalf("put subscription: %v", err)
	}
	if err := db.PutPublishToken(&config.PublishToken{
		ID: "hash-page", Name: "p1", Enabled: true, Prefix: "phs_vm~abc",
		CreatedAt: time.Now(),
		Entries:   []config.PublishEntry{{Name: "n1", SourceKind: config.PublishSourceMapping, SourceRef: "M1"}},
	}); err != nil {
		t.Fatalf("put token: %v", err)
	}
	s := NewAdminServer(&config.AdminConfig{Enabled: true})
	rec := httptest.NewRecorder()
	s.handleSubscriptionsPage(rec, httptest.NewRequest(http.MethodGet, "/subscriptions", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("page status = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`id="sub-card"`, `id="publish-card"`, `data-name="S1"`, `data-name="p1"`, `id="publish-modal"`, `data-label="Status"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("subscriptions page missing %q", want)
		}
	}

	// /publish is kept as a redirect to the unified page.
	rec = httptest.NewRecorder()
	s.handlePublishPage(rec, httptest.NewRequest(http.MethodGet, "/publish", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("/publish status = %d, want 302", rec.Code)
	}
}

func TestSubscriptionDetailAndNodesFields(t *testing.T) {
	initPublishTestDB(t)
	if err := db.PutSubscription(&config.Subscription{
		Name: "s1", URL: "https://example.com/sub", UserAgent: "ua/1",
		DNS: &config.ClashDNS{ProxyServerNameserver: []string{"https://doh.example/dns-query"}},
	}); err != nil {
		t.Fatalf("put sub: %v", err)
	}
	if err := db.PutSubscriptionNodes("s1", map[string]*config.Proxy{
		"H1": {Name: "H1", Type: config.ProxyH_TUNNEL, Server: "h.example", Port: 443, URL: "https://h.example/tunnel"},
	}); err != nil {
		t.Fatalf("put nodes: %v", err)
	}
	s := &AdminServer{}

	rec := httptest.NewRecorder()
	s.apiSubscriptionActions(rec, httptest.NewRequest(http.MethodGet, "/api/subscriptions/s1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d body=%s", rec.Code, rec.Body.String())
	}
	var detail struct {
		Name string `json:"name"`
		DNS  struct {
			ProxyServerNameserver []string `json:"proxy-server-nameserver"`
		} `json:"dns"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.Name != "s1" || len(detail.DNS.ProxyServerNameserver) != 1 {
		t.Fatalf("detail = %+v", detail)
	}

	rec = httptest.NewRecorder()
	s.apiSubscriptionActions(rec, httptest.NewRequest(http.MethodGet, "/api/subscriptions/s1/nodes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("nodes status = %d body=%s", rec.Code, rec.Body.String())
	}
	var nodes []struct {
		Name   string       `json:"name"`
		Fields []proxyField `json:"fields"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &nodes); err != nil {
		t.Fatalf("decode nodes: %v", err)
	}
	if len(nodes) != 1 || nodes[0].Name != "H1" {
		t.Fatalf("nodes = %+v", nodes)
	}
	foundURL := false
	for _, f := range nodes[0].Fields {
		if f.Key == "url" && f.Value == "https://h.example/tunnel" {
			foundURL = true
		}
	}
	if !foundURL {
		t.Fatalf("node fields lost h_tunnel url: %+v", nodes[0].Fields)
	}
}
