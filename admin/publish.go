package admin

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"phaethon/config"
	"phaethon/db"
	"phaethon/util"
)

const publishTokenPrefix = "phs_"

// newPublishSecret builds phs_<holder>~<secret>. The holder segment lets any
// entry node reverse-proxy /sub to the node that owns the token over the mesh,
// mirroring pho_ onboarding tokens. Holderless legacy tokens remain local-only.
func newPublishSecret(holder string) (string, string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	enc := base64.RawURLEncoding.EncodeToString(buf)
	secret := publishTokenPrefix + enc
	if holder != "" {
		secret = publishTokenPrefix + holder + "~" + enc
	}
	prefix := secret
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	return secret, prefix, nil
}

// parsePublishTokenHolder extracts the routing holder from phs_<holder>~<secret>.
// Legacy phs_<secret> tokens return holder="" with ok=true (serve locally only).
// A malformed holder/secret returns ok=false so callers answer 404.
func parsePublishTokenHolder(raw string) (holder string, ok bool) {
	if !strings.HasPrefix(raw, publishTokenPrefix) {
		return "", false
	}
	rest := strings.TrimPrefix(raw, publishTokenPrefix)
	h, secret, found := strings.Cut(rest, "~")
	if !found {
		return "", true
	}
	if !onboardingNodePattern.MatchString(h) || len(secret) < 16 {
		return "", false
	}
	return h, true
}

// apiPublishTokens handles GET/POST /api/publish-tokens.
func (s *AdminServer) apiPublishTokens(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		tokens, err := db.ListPublishTokens()
		if err != nil {
			httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		jsonResponse(w, tokens)

	case http.MethodPost:
		var req publishTokenRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		name, entries, err := req.normalize()
		if err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		if existing, _ := findPublishTokenByName(name); existing != nil {
			httpError(w, "name already exists", http.StatusConflict)
			return
		}
		secret, prefix, err := newPublishSecret(s.selfNodeID)
		if err != nil {
			httpError(w, "generate token fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		now := time.Now()
		t := &config.PublishToken{
			ID:        db.HashAPIKey(secret),
			Name:      name,
			Holder:    s.selfNodeID,
			Prefix:    prefix,
			Enabled:   req.enabled(),
			ExpiresAt: req.ExpiresAt,
			CreatedAt: now,
			Entries:   entries,
		}
		if err := db.PutPublishToken(t); err != nil {
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		util.LogModuleInfo("admin", "publish token created: name=%s prefix=%s entries=%d", name, prefix, len(entries))
		db.BumpRuntimeVersion("publish-tokens")
		jsonResponse(w, map[string]interface{}{"token": secret, "record": t})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiPublishTokenItem handles /api/publish-tokens/{name} and its actions.
func (s *AdminServer) apiPublishTokenItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/publish-tokens/")
	if rest == "" {
		httpError(w, "invalid name", http.StatusBadRequest)
		return
	}
	parts := strings.SplitN(rest, "/", 2)
	name, _ := url.PathUnescape(parts[0])
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}
	if name == "" {
		httpError(w, "invalid name", http.StatusBadRequest)
		return
	}
	t, err := findPublishTokenByName(name)
	if err != nil || t == nil {
		httpError(w, "not found", http.StatusNotFound)
		return
	}

	switch {
	case action == "rotate":
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		secret, prefix, err := newPublishSecret(s.selfNodeID)
		if err != nil {
			httpError(w, "generate token fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		oldID := t.ID
		t.ID = db.HashAPIKey(secret)
		t.Holder = s.selfNodeID
		t.Prefix = prefix
		t.LastUsedAt = nil
		// Write the new record first so a failed write leaves the old token
		// working instead of locking the publisher out.
		if err := db.PutPublishToken(t); err != nil {
			httpError(w, "rotate fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if oldID != "" && oldID != t.ID {
			if err := db.DeletePublishToken(oldID); err != nil {
				util.LogModuleWarn("admin", "publish token rotate: drop old %s failed: %v", t.Name, err)
			}
		}
		util.LogModuleInfo("admin", "publish token rotated: name=%s prefix=%s", name, prefix)
		db.BumpRuntimeVersion("publish-tokens")
		jsonResponse(w, map[string]interface{}{"token": secret, "record": t})

	case action == "preview":
		if r.Method != http.MethodGet {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		src := s.buildPublishSources(t)
		body, err := config.RenderPublishYAML(t, src)
		if err != nil {
			httpError(w, "render fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		skipped := make([]string, 0)
		nodes := make([]map[string]interface{}, 0, len(t.Entries))
		for _, e := range t.Entries {
			label := e.Name
			if label == "" {
				label = e.SourceRef
				if e.NodeRef != "" {
					label += "/" + e.NodeRef
				}
			}
			proxy := config.ResolvePublishEntry(e, src)
			if proxy == nil {
				skipped = append(skipped, label)
				continue
			}
			name := e.Name
			if name == "" {
				name = proxy.Name
			}
			if name == "" {
				name = label
			}
			var fields []proxyField
			if e.SourceKind == config.PublishSourceMapping {
				for _, m := range src.Mappings {
					if m != nil && m.Name == e.SourceRef {
						fields = mappingProtocolFields(m)
						break
					}
				}
				if e.SkipCertVerify {
					fields = append(fields, proxyField{Key: "skip-cert-verify", Value: "true"})
				}
			} else {
				fields = proxyProtocolFields(proxy)
			}
			nodes = append(nodes, map[string]interface{}{
				"name":        name,
				"source_kind": e.SourceKind,
				"source_ref":  e.SourceRef,
				"node_ref":    e.NodeRef,
				"type":        proxy.Type,
				"server":      proxy.Server,
				"port":        proxy.Port,
				"fields":      fields,
				"p2p":         e.P2P,
				"p2p-udp":     e.P2PUDP,
				"v2":          e.V2,
				"udp":         e.UDP,
			})
		}
		jsonResponse(w, map[string]interface{}{
			"yaml":     string(body),
			"skipped":  skipped,
			"nodes":    nodes,
			"total":    len(t.Entries),
			"rendered": len(t.Entries) - len(skipped),
		})

	case action == "renew":
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ExpiresAt *time.Time `json:"expires_at"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		t.ExpiresAt = req.ExpiresAt
		if err := db.PutPublishToken(t); err != nil {
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		db.BumpRuntimeVersion("publish-tokens")
		jsonResponse(w, t)

	case action != "":
		httpError(w, "not found", http.StatusNotFound)

	case r.Method == http.MethodGet:
		jsonResponse(w, t)

	case r.Method == http.MethodPut:
		var req publishTokenRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		newName, entries, err := req.normalize()
		if err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		if newName != name {
			if other, _ := findPublishTokenByName(newName); other != nil {
				httpError(w, "name already exists", http.StatusConflict)
				return
			}
		}
		t.Name = newName
		t.Enabled = req.enabled()
		t.ExpiresAt = req.ExpiresAt
		t.Entries = entries
		if err := db.PutPublishToken(t); err != nil {
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		db.BumpRuntimeVersion("publish-tokens")
		jsonResponse(w, t)

	case r.Method == http.MethodDelete:
		if err := db.DeletePublishToken(t.ID); err != nil {
			httpError(w, "delete fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		util.LogModuleInfo("admin", "publish token deleted: name=%s prefix=%s", t.Name, t.Prefix)
		db.BumpRuntimeVersion("publish-tokens")
		jsonResponse(w, map[string]interface{}{"ok": true})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiPublishSources lists mappings and subscription nodes available as publish
// sources. Reverse/direct mappings are excluded because they cannot be dialed.
func (s *AdminServer) apiPublishSources(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	type mappingSource struct {
		Name string `json:"name"`
		Type string `json:"type"`
		Port int    `json:"port"`
	}
	type nodeSource struct {
		Name           string `json:"name"`
		Type           string `json:"type"`
		Server         string `json:"server"`
		Port           int    `json:"port"`
		P2P            bool   `json:"p2p"`
		P2PUDP         bool   `json:"p2p-udp"`
		V2             bool   `json:"v2"`
		UDP            bool   `json:"udp"`
		SkipCertVerify bool   `json:"skip-cert-verify"`
	}
	type subSource struct {
		Name  string       `json:"name"`
		Nodes []nodeSource `json:"nodes"`
	}

	mappings, _ := db.ListMappings()
	outMappings := make([]mappingSource, 0, len(mappings))
	for _, m := range mappings {
		if m == nil || !m.IsEnabled() || m.ReverseAddress != "" || m.ReverseProxy != "" {
			continue
		}
		if m.Type == "direct" || m.Type == "DIRECT" {
			continue
		}
		outMappings = append(outMappings, mappingSource{Name: m.Name, Type: m.Type, Port: m.Port})
	}

	subs, _ := db.ListSubscriptions()
	outSubs := make([]subSource, 0, len(subs))
	for _, sub := range subs {
		if sub == nil || !sub.IsEnabled() {
			continue
		}
		nodes, _ := db.GetSubscriptionNodes(sub.Name)
		list := make([]nodeSource, 0, len(nodes))
		for _, p := range nodes {
			if p == nil {
				continue
			}
			list = append(list, nodeSource{
				Name: p.Name, Type: p.Type, Server: p.Server, Port: p.Port,
				P2P:            p.P2P != nil && *p.P2P,
				P2PUDP:         p.P2PUDP != nil && *p.P2PUDP,
				V2:             p.V2,
				UDP:            p.UDP != nil && *p.UDP,
				SkipCertVerify: p.SkipCertVerify,
			})
		}
		outSubs = append(outSubs, subSource{Name: sub.Name, Nodes: list})
	}

	jsonResponse(w, map[string]interface{}{"mappings": outMappings, "subscriptions": outSubs})
}

type publishTokenRequest struct {
	Name      string                `json:"name"`
	Enabled   *bool                 `json:"enabled"`
	ExpiresAt *time.Time            `json:"expires_at"`
	Entries   []config.PublishEntry `json:"entries"`
}

func (r *publishTokenRequest) enabled() bool {
	if r == nil || r.Enabled == nil {
		return true
	}
	return *r.Enabled
}

func (r *publishTokenRequest) normalize() (string, []config.PublishEntry, error) {
	name := strings.TrimSpace(r.Name)
	if name == "" {
		return "", nil, errBadRequest("name required")
	}
	if len(name) > 64 {
		return "", nil, errBadRequest("name too long")
	}
	entries := make([]config.PublishEntry, 0, len(r.Entries))
	for _, e := range r.Entries {
		e.Name = strings.TrimSpace(e.Name)
		e.SourceRef = strings.TrimSpace(e.SourceRef)
		e.NodeRef = strings.TrimSpace(e.NodeRef)
		e.Type = strings.TrimSpace(e.Type)
		e.URL = strings.TrimSpace(e.URL)
		e.Server = strings.TrimSpace(e.Server)
		e.Sni = strings.TrimSpace(e.Sni)
		e.Username = strings.TrimSpace(e.Username)
		switch e.SourceKind {
		case config.PublishSourceMapping:
			if e.SourceRef == "" {
				return "", nil, errBadRequest("mapping entry needs source_ref")
			}
		case config.PublishSourceSubscription:
			if e.SourceRef == "" || e.NodeRef == "" {
				return "", nil, errBadRequest("subscription entry needs source_ref and node_ref")
			}
		case config.PublishSourceProxy:
			if e.Name == "" {
				return "", nil, errBadRequest("proxy entry needs name")
			}
			if e.Type == "" {
				return "", nil, errBadRequest("proxy entry needs type")
			}
			if e.URL == "" && (e.Server == "" || e.Port <= 0) {
				return "", nil, errBadRequest("proxy entry needs server/port or url")
			}
		default:
			return "", nil, errBadRequest("invalid source_kind: " + e.SourceKind)
		}
		if e.Port < 0 || e.Port > 65535 {
			return "", nil, errBadRequest("port out of range")
		}
		entries = append(entries, e)
	}
	return name, entries, nil
}

func errBadRequest(msg string) error { return fmt.Errorf("%s", msg) }

func findPublishTokenByName(name string) (*config.PublishToken, error) {
	tokens, err := db.ListPublishTokens()
	if err != nil {
		return nil, err
	}
	for _, t := range tokens {
		if t.Name == name {
			return t, nil
		}
	}
	return nil, nil
}

// ===== Public subscription endpoint =====

const (
	publishRateLimit  = 60
	publishRateWindow = time.Minute
)

type publishRateState struct {
	count int
	reset time.Time
}

var (
	publishRateMu sync.Mutex
	publishRates  = make(map[string]*publishRateState)
)

func publishRateAllowed(token string) bool {
	now := time.Now()
	publishRateMu.Lock()
	defer publishRateMu.Unlock()
	st, ok := publishRates[token]
	if !ok || now.After(st.reset) {
		publishRates[token] = &publishRateState{count: 1, reset: now.Add(publishRateWindow)}
		if len(publishRates) > 1024 {
			for k, v := range publishRates {
				if now.After(v.reset) {
					delete(publishRates, k)
				}
			}
		}
		return true
	}
	if st.count >= publishRateLimit {
		return false
	}
	st.count++
	return true
}

// buildPublishSources assembles the live sources a token renders from:
// local mappings plus the subscription node pools referenced by its entries.
func (s *AdminServer) buildPublishSources(t *config.PublishToken) config.PublishSources {
	src := config.PublishSources{Mappings: nil, NodesBySubscription: map[string]map[string]*config.Proxy{}}
	if mesh, err := db.GetMeshConfig(); err == nil && mesh != nil {
		src.NodeID = mesh.NodeID
	}
	if mappings, err := db.ListMappings(); err == nil {
		src.Mappings = mappings
	}
	if t != nil {
		for _, e := range t.Entries {
			if e.SourceKind != config.PublishSourceSubscription {
				continue
			}
			if _, ok := src.NodesBySubscription[e.SourceRef]; ok {
				continue
			}
			nodes, _ := db.GetSubscriptionNodes(e.SourceRef)
			src.NodesBySubscription[e.SourceRef] = nodes
		}
	}
	return src
}

// handlePublishSub serves GET /sub/{token} as Clash YAML. It is public: the
// path token is the only credential and every failure looks like 404 so the
// endpoint cannot be used to probe token existence or state.
func (s *AdminServer) handlePublishSub(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	// 静态入网安装脚本：无 token、无入口信息，信任锚在 out-of-band 命令里。
	if r.URL.Path == "/sub/install.ps1" || r.URL.Path == "/sub/install.sh" {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		s.serveOnboardingInstallScript(w, strings.TrimPrefix(r.URL.Path, "/sub/"))
		return
	}

	if r.Method != http.MethodGet {
		// 入网分发统一 404（不泄露端点存在），订阅发布保留 405。
		if !strings.HasPrefix(strings.TrimPrefix(r.URL.Path, "/sub/"), onboardingTokenPrefix) {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
	}
	token := strings.TrimPrefix(r.URL.Path, "/sub/")
	// 一键入网与订阅发布共用公网 /sub 面：pho_ 走入网分发，phs_ 保持订阅。
	if strings.HasPrefix(token, onboardingTokenPrefix) {
		if !publishRateAllowed(token) {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		s.handleOnboardingSub(w, r, r.URL.Path)
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !strings.HasPrefix(token, publishTokenPrefix) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if !publishRateAllowed(token) {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}

	// phs_<holder>~<secret>: any entry node may serve the token. The holder
	// owns the token/entries, so non-holder entries reverse-proxy over the mesh
	// exactly like pho_ onboarding. Legacy phs_<secret> is local-only.
	holder, ok := parsePublishTokenHolder(token)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if holder != "" && s.selfNodeID != "" && holder != s.selfNodeID {
		s.proxyPublishSub(w, r, holder, token)
		return
	}

	t, err := db.FindPublishTokenBySecret(token)
	if err != nil || t == nil || !t.IsUsable(time.Now()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	src := s.buildPublishSources(t)

	body, err := config.RenderPublishYAML(t, src)
	if err != nil {
		util.LogModuleWarn("admin", "render publish %s failed: %v", t.Prefix, err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	if t.LastUsedAt == nil || time.Since(*t.LastUsedAt) > time.Minute {
		if terr := db.TouchPublishToken(t.ID, time.Now()); terr != nil {
			util.LogModuleWarn("admin", "touch publish token %s failed: %v", t.Prefix, terr)
		}
	}

	util.LogModuleInfo("admin", "publish subscription served: prefix=%s ip=%s entries=%s",
		t.Prefix, remoteIP(r), strconv.Itoa(len(t.Entries)))
	w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
	w.Write(body)
}

// proxyPublishSub forwards a non-holder entry's /sub/<token> to the holder over
// the mesh mTLS console transport. Every failure is 404 so entries cannot be
// used to probe token existence; the holder decides validity.
func (s *AdminServer) proxyPublishSub(w http.ResponseWriter, r *http.Request, holder, token string) {
	svcHost, transport, err := s.meshProxyTarget(holder)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	path := "/sub/" + token
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "https"
			pr.Out.URL.Host = svcHost
			pr.Out.URL.Path = path
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = ""
			pr.Out.Host = svcHost
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-Admin-Token")
		},
		Transport: transport,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			util.LogModuleWarn("admin", "publish proxy to %s failed: %v", holder, err)
			w.WriteHeader(http.StatusNotFound)
		},
	}
	proxy.ServeHTTP(w, r)
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
