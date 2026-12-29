package config

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// p2pIdentityOptionalDefault is the node-level fallback for links without an
// explicit p2p-identity-optional value. Migration releases default to optional
// so an outer-layer node can be upgraded before peers understand inner mTLS;
// after fleet convergence the node-level mode is switched to required.
var p2pIdentityOptionalDefault atomic.Bool

func init() {
	p2pIdentityOptionalDefault.Store(true)
}

// SetP2PIdentityOptionalDefault applies the node-level mesh trust mode.
func SetP2PIdentityOptionalDefault(optional bool) {
	p2pIdentityOptionalDefault.Store(optional)
}

// P2PIdentityOptionalDefault reports the node-level fallback policy.
func P2PIdentityOptionalDefault() bool {
	return p2pIdentityOptionalDefault.Load()
}

// ========== Proxy ==========

const (
	ProxyDIRECT    = "DIRECT"
	ProxyREJECT    = "REJECT"
	ProxySERVER    = "SERVER"
	ProxyTROJAN    = "TROJAN"
	ProxySOCKS5    = "SOCKS5"
	ProxyH_TUNNEL  = "H_TUNNEL"
	ProxyHYSTERIA2 = "HYSTERIA2"
	ProxyHTTP      = "HTTP"
	ProxyHTTPS     = "HTTPS"
	ProxyVLESS     = "VLESS"
	ProxyANYTLS    = "ANYTLS"
	ProxySSH       = "SSH"
)

// ProxyWSOpts mirrors Clash's ws-opts for VLESS/VMess WebSocket transports.
type ProxyWSOpts struct {
	Path    string            `yaml:"path,omitempty" json:"path,omitempty"`
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
}

type Proxy struct {
	Name                 string `yaml:"name" json:"name"`
	Enabled              *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Type                 string `yaml:"type" json:"type"`
	Server               string `yaml:"server" json:"server,omitempty"`
	Port                 int    `yaml:"port" json:"port,omitempty"`
	Username             string `yaml:"username,omitempty" json:"username,omitempty"`
	Password             string `yaml:"password,omitempty" json:"password,omitempty"`
	PrivateKey           string `yaml:"private-key,omitempty" json:"private-key,omitempty"`
	PrivateKeyPassphrase string `yaml:"private-key-passphrase,omitempty" json:"private-key-passphrase,omitempty"`
	UUID                 string `yaml:"uuid,omitempty" json:"uuid,omitempty"`
	Sni                  string `yaml:"sni,omitempty" json:"sni,omitempty"`
	Servername           string `yaml:"servername,omitempty" json:"servername,omitempty"` // VLESS REALITY uses servername instead of sni
	SkipCertVerify       bool   `yaml:"skip-cert-verify,omitempty" json:"skip-cert-verify,omitempty"`
	UDP                  *bool  `yaml:"udp,omitempty" json:"udp,omitempty"`
	P2P                  *bool  `yaml:"p2p,omitempty" json:"p2p,omitempty"`
	P2PUDP               *bool  `yaml:"p2p-udp,omitempty" json:"p2p-udp,omitempty"`
	// P2PIdentityOptional is an explicit active-link exception. nil inherits the
	// node-level p2p-identity-mode; true permits a legacy plaintext session;
	// false forces required. Identity policy is local-only: published/subscribed
	// values are ignored; only a local LinkOverride may set the exception.
	P2PIdentityOptional *bool `yaml:"p2p-identity-optional,omitempty" json:"p2p-identity-optional,omitempty"`
	// PathMTU is the underlay path MTU this link's UDP leg traverses, declared
	// by the operator. Absent/0 means undeclared (keep the 1400 overlay
	// budget). One value drives leg datagram sizing, inner-IP fragmentation
	// and MSS for this link.
	PathMTU        *int   `yaml:"path-mtu,omitempty" json:"path-mtu,omitempty"`
	V2             bool   `yaml:"v2,omitempty" json:"v2,omitempty"`
	Cipher         string `yaml:"cipher,omitempty" json:"cipher,omitempty"`
	Tfo            bool   `yaml:"tfo,omitempty" json:"tfo,omitempty"`
	URL            string `yaml:"url,omitempty" json:"url,omitempty"`
	ViaProxy       string `yaml:"via,omitempty" json:"via,omitempty"`                           // 通过哪个代理建立连接
	HealthCheckURL string `yaml:"health-check-url,omitempty" json:"health-check-url,omitempty"` // 健康检查 URL，配置后会通过代理发送实际请求验证
	ReverseAddress string `yaml:"reverse-address,omitempty" json:"reverse-address,omitempty"`
	UpBps          int64  `yaml:"up-bps,omitempty" json:"up-bps,omitempty"`
	DownBps        int64  `yaml:"down-bps,omitempty" json:"down-bps,omitempty"`
	// Up/Down are the Clash/Mihomo shorthand bandwidth fields (in Mbps).
	// They are converted to UpBps/DownBps (bytes per second) during Init.
	Up   int64 `yaml:"up,omitempty" json:"up,omitempty"`
	Down int64 `yaml:"down,omitempty" json:"down,omitempty"`

	// VLESS/XTLS/REALITY fields
	Flow        string            `yaml:"flow,omitempty" json:"flow,omitempty"`
	Fingerprint string            `yaml:"client-fingerprint,omitempty" json:"client-fingerprint,omitempty"`
	RealityOpts map[string]string `yaml:"reality-opts,omitempty" json:"reality-opts,omitempty"`

	// Transport selects the VLESS stream carrier: "" / "tcp" or "ws".
	Transport string       `yaml:"network,omitempty" json:"transport,omitempty"`
	WSPath    string       `yaml:"ws-path,omitempty" json:"ws-path,omitempty"`
	WSHost    string       `yaml:"ws-host,omitempty" json:"ws-host,omitempty"`
	WSOpts    *ProxyWSOpts `yaml:"ws-opts,omitempty" json:"ws-opts,omitempty"`

	// PinSHA256 pins the server leaf certificate by SHA-256 (hex), used by
	// subscription URI "pinSHA256".
	PinSHA256 string `yaml:"pinSHA256,omitempty" json:"pin-sha256,omitempty"`

	// ALPN lists TLS ALPN protocols required by the server (Clash "alpn").
	ALPN []string `yaml:"alpn,omitempty" json:"alpn,omitempty"`

	SourceGroup string `yaml:"-" json:"-"` // 来源订阅组名，手动配置为空
	Next        *Proxy `yaml:"-" json:"-"`
	// ServerResolver resolves this node's server hostname. It is scoped to the
	// owning subscription so one provider's nameservers can never answer for
	// another provider's nodes. Nil keeps OS resolution.
	ServerResolver  ProxyResolver `yaml:"-" json:"-"`
	UpRateLimiter   *RateLimiter  `yaml:"-" json:"-"`
	DownRateLimiter *RateLimiter  `yaml:"-" json:"-"`
}

// ProxyResolver resolves a proxy-server hostname for one subscription scope.
type ProxyResolver interface {
	LookupHost(ctx context.Context, host string) ([]string, error)
}

// IsEnabled reports whether the proxy is enabled. Omitted or nil means enabled.
func (p *Proxy) IsEnabled() bool {
	if p == nil || p.Enabled == nil {
		return true
	}
	return *p.Enabled
}

// IsP2PCompatibleType reports whether the proxy type supports the P2P/mesh data path.
func IsP2PCompatibleType(typ string) bool {
	return strings.EqualFold(typ, "socks5") || strings.EqualFold(typ, "trojan") || strings.EqualFold(typ, "h_tunnel")
}

// IsP2P reports whether P2P is enabled for this proxy.
// Explicit value wins; an omitted flag means disabled, regardless of type.
// Every compatible type can be switched on or off: without P2P the dialer falls
// back to the protocol handshake (h_tunnel then talks to its HTTP-tunnel server
// directly).
func (p *Proxy) IsP2P() bool {
	if p == nil {
		return false
	}
	if !IsP2PCompatibleType(p.Type) {
		return false
	}
	return p.P2P != nil && *p.P2P
}

// SameP2PSession reports whether two versions of the same proxy would start an
// identical P2P carrier. Runtime-only fields (resolved Next, rate limiters) are
// ignored; every persisted field that a running peer may read is compared, so a
// config save that changed nothing does not tear the session down.
func (p *Proxy) SameP2PSession(other *Proxy) bool {
	if p == nil || other == nil {
		return p == other
	}
	a, b := *p, *other
	a.Next, b.Next = nil, nil
	a.UpRateLimiter, b.UpRateLimiter = nil, nil
	a.DownRateLimiter, b.DownRateLimiter = nil, nil
	return reflect.DeepEqual(a, b)
}

// IsP2PUDP reports whether the optional UDP data leg is enabled for this proxy.
// Link-level: each TCP session of this proxy negotiates its own UDP leg via gossip.
// First release only supports SOCKS5 (the only type whose UDP path is real UDP on
// the wire); other types return false (treated as disabled). Defaults to false —
// absent or disabled is bit-identical to today's pure-TCP behavior.
func (p *Proxy) IsP2PUDP() bool {
	if p == nil {
		return false
	}
	// Any P2P-capable carrier can open the direct UDP leg: the proxy is only
	// the control channel, so SOCKS5/Trojan/h_tunnel all qualify.
	if !p.IsP2P() {
		return false
	}
	return p.P2PUDP != nil && *p.P2PUDP
}

// IsP2PUDPSet reports the stored UDP-leg option regardless of whether P2P is
// currently enabled. The console keeps sub-options visible (greyed) while the
// parent P2P switch is off, so it must not use the effective IsP2PUDP().
func (p *Proxy) IsP2PUDPSet() bool {
	return p != nil && p.P2PUDP != nil && *p.P2PUDP
}

// IsP2PIdentityOptional reports whether this active link permits a legacy
// plaintext P2P session. nil inherits the node-level migration/required mode.
func (p *Proxy) IsP2PIdentityOptional() bool {
	if p == nil || p.P2PIdentityOptional == nil {
		return P2PIdentityOptionalDefault()
	}
	return *p.P2PIdentityOptional
}

// PathMTUValue returns the declared underlay path MTU for this link, or 0 when
// absent. Values outside [576,1500] are treated as undeclared: a nonsense
// declaration must not silently shrink every packet on the link.
func (p *Proxy) PathMTUValue() int {
	if p == nil || p.PathMTU == nil {
		return 0
	}
	m := *p.PathMTU
	if m < 576 || m > 1500 {
		return 0
	}
	return m
}

// IsV2 reports whether the v2 data path is enabled for this proxy.
// V2 requires P2P to also be enabled. Defaults to false.
func (p *Proxy) IsV2() bool {
	if p == nil {
		return false
	}
	if !p.IsP2P() {
		return false
	}
	return p.V2
}

// IsUDP reports whether UDP is enabled for this proxy.
// Explicit value wins; an omitted flag means disabled.
func (p *Proxy) IsUDP() bool {
	if p == nil {
		return false
	}
	isCompatible := strings.EqualFold(p.Type, "socks5") || strings.EqualFold(p.Type, "trojan") || strings.EqualFold(p.Type, "h_tunnel") || strings.EqualFold(p.Type, "hysteria2") || strings.EqualFold(p.Type, "vless")
	if !isCompatible {
		return false
	}
	return p.UDP != nil && *p.UDP
}

func SingletonProxy(typ string) *Proxy {
	return &Proxy{Type: typ}
}

// IsDirect reports whether this proxy means a direct (non-proxied) dial.
// A nil proxy (no rule matched) also dials direct.
func (p *Proxy) IsDirect() bool {
	return p == nil || strings.EqualFold(p.Type, ProxyDIRECT)
}

// ========== Mapping ==========

type Mapping struct {
	Name    string `yaml:"name" json:"name"`
	Enabled *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Type    string `yaml:"type" json:"type"`
	Port    int    `yaml:"port" json:"port"`
	// ListenAddr is the address the inbound listener binds to.
	// Empty means "0.0.0.0" (all interfaces), preserving historical behavior.
	ListenAddr            string `yaml:"listen-addr,omitempty" json:"listen-addr,omitempty"`
	ReverseAddress        string `yaml:"reverse-address,omitempty" json:"reverse-address,omitempty"`
	ReverseProxy          string `yaml:"reverse-proxy,omitempty" json:"reverse-proxy,omitempty"`
	ReverseMaxConnections int    `yaml:"reverse-max-connections,omitempty" json:"reverse-max-connections,omitempty"`
	ReverseRetryInterval  int64  `yaml:"reverse-retry-interval,omitempty" json:"reverse-retry-interval,omitempty"`
	DstHost               string `yaml:"dst-host,omitempty" json:"dst-host,omitempty"`
	DstPort               int    `yaml:"dst-port,omitempty" json:"dst-port,omitempty"`
	Username              string `yaml:"username,omitempty" json:"username,omitempty"`
	Password              string `yaml:"password,omitempty" json:"password,omitempty"`
	Sni                   string `yaml:"sni,omitempty" json:"sni,omitempty"`
	// P2PIdentityOptional is the explicit passive-side exception for this
	// mapping. nil inherits the node-level mode; true accepts legacy plaintext
	// (a TLS-initiating peer still needs full mTLS); false forces required.
	P2PIdentityOptional *bool `yaml:"p2p-identity-optional,omitempty" json:"p2p-identity-optional,omitempty"`
}

// IsEnabled reports whether the mapping is enabled. Omitted or nil means enabled.
func (m *Mapping) IsEnabled() bool {
	if m == nil || m.Enabled == nil {
		return true
	}
	return *m.Enabled
}

// IsP2PIdentityOptional reports whether this passive mapping accepts legacy
// plaintext P2P sessions. nil inherits the node-level mode.
func (m *Mapping) IsP2PIdentityOptional() bool {
	if m == nil || m.P2PIdentityOptional == nil {
		return P2PIdentityOptionalDefault()
	}
	return *m.P2PIdentityOptional
}

// ========== ProxyGroup ==========

const (
	GroupSelect      = "select"
	GroupLoadBalance = "load-balance"
	GroupBest        = "best"
	// GroupFallback picks the first healthy member in list order (priority
	// failover), matching Clash/Mihomo "fallback" semantics. Unlike best it does
	// not compare latency; unlike select it reacts to health.
	GroupFallback = "fallback"
)

// Health-check sampling thresholds.
// Standard url-test/fallback semantics: one failed probe marks the member
// unhealthy and one success restores it. Flapping is handled by the EWMA
// latency (best groups) and health-check-tolerance, not by long retry streaks
// that delay failover for minutes.
const (
	healthFailThreshold    = 1
	healthSuccessThreshold = 1
	// EWMA factors: latency is smoothed so one spike cannot reorder a best
	// group; jitter is the EWMA of |sample - smoothed|; success rate tracks the
	// rolling check outcome for display and diagnostics.
	healthLatencyAlpha = 0.3
	healthJitterAlpha  = 0.2
	healthSuccessAlpha = 0.2
)

type healthStatus struct {
	latency       time.Duration
	smoothLatency time.Duration
	jitter        time.Duration
	successRate   float64
	observed      int
	checkMode     string
	alive         bool
	failCount     int
	successCount  int
	lastCheck     time.Time
	lastError     string
}

func (h *healthStatus) score() time.Duration {
	if h.smoothLatency > 0 {
		return h.smoothLatency
	}
	return h.latency
}

// observe updates the rolling quality metrics for one check result.
func (h *healthStatus) observe(alive bool, latency time.Duration, mode string) {
	h.lastCheck = time.Now()
	if mode != "" {
		h.checkMode = mode
	}
	if alive && latency > 0 {
		if h.smoothLatency <= 0 {
			h.smoothLatency = latency
		} else {
			diff := latency - h.smoothLatency
			if diff < 0 {
				diff = -diff
			}
			if h.jitter == 0 {
				h.jitter = diff
			} else {
				h.jitter = time.Duration((1-healthJitterAlpha)*float64(h.jitter) + healthJitterAlpha*float64(diff))
			}
			h.smoothLatency = time.Duration((1-healthLatencyAlpha)*float64(h.smoothLatency) + healthLatencyAlpha*float64(latency))
		}
	}
	success := 0.0
	if alive {
		success = 1
	}
	if h.observed == 0 {
		h.successRate = success
	} else {
		h.successRate = h.successRate*(1-healthSuccessAlpha) + success*healthSuccessAlpha
	}
	h.observed++
}

// LinkOverride is a consumer-side override for one subscription node. A nil
// field follows the published value; a non-nil field forces it locally.
type LinkOverride struct {
	P2P                 *bool `json:"p2p,omitempty" yaml:"p2p,omitempty"`
	P2PUDP              *bool `json:"p2p-udp,omitempty" yaml:"p2p-udp,omitempty"`
	P2PIdentityOptional *bool `json:"p2p-identity-optional,omitempty" yaml:"p2p-identity-optional,omitempty"`
	V2                  *bool `json:"v2,omitempty" yaml:"v2,omitempty"`
	UDP                 *bool `json:"udp,omitempty" yaml:"udp,omitempty"`
}

// IsZero reports whether the override carries no forced field.
func (o LinkOverride) IsZero() bool {
	return o.P2P == nil && o.P2PUDP == nil && o.P2PIdentityOptional == nil && o.V2 == nil && o.UDP == nil
}

type Subscription struct {
	Name      string `yaml:"name" json:"name"`
	Enabled   *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	URL       string `yaml:"url" json:"url"`
	Interval  *int   `yaml:"interval" json:"interval,omitempty"` // seconds
	UserAgent string `yaml:"user-agent,omitempty" json:"user-agent,omitempty"`

	// Overrides holds per-node local switch overrides, keyed by node name.
	// nil = follow the subscription; non-nil = force locally.
	Overrides map[string]LinkOverride `yaml:"node-overrides,omitempty" json:"node-overrides,omitempty"`

	// DNS caches the provider's `dns:` section so proxy-server hostnames keep
	// resolving through its nameservers across restarts and DB fallbacks.
	DNS *ClashDNS `yaml:"dns,omitempty" json:"dns,omitempty"`

	// Resolver is the provider-scoped nameserver built from DNS. It is
	// runtime-only and shared by every node of this subscription.
	Resolver ProxyResolver `yaml:"-" json:"-"`

	// SubProxies is the parsed node pool. It is runtime-only and not persisted.
	SubProxies map[string]*Proxy `yaml:"-" json:"-"`
	SubMu      sync.RWMutex      `yaml:"-" json:"-"`
}

// SetNodes replaces the subscription node pool and sets SourceGroup to the
// subscription name so health checks can distinguish subscription nodes from
// manual proxies.
func (s *Subscription) SetNodes(nodes []*Proxy) {
	EnsureSubscriptionResolver(s)
	s.SubMu.Lock()
	defer s.SubMu.Unlock()
	s.SubProxies = make(map[string]*Proxy)
	for _, p := range nodes {
		if p == nil {
			continue
		}
		// Clone so the caller's (raw, persisted) slice keeps the published
		// values; overrides only affect the runtime pool.
		cp := *p
		q := &cp
		if q.Name == "" {
			q.Name = fmt.Sprintf("%s:%d", q.Server, q.Port)
		}
		q.SourceGroup = s.Name
		q.ServerResolver = s.Resolver
		if ov, ok := s.Overrides[q.Name]; ok {
			applyLinkOverride(q, ov)
		}
		s.SubProxies[q.Name] = q
	}
}

// ApplyOverridesTo mutates a freshly loaded node pool in place. Matcher
// snapshots are rebuilt from raw DB data, so applying here keeps the data
// plane consistent with the consumer's local overrides.
func (s *Subscription) ApplyOverridesTo(nodes map[string]*Proxy) {
	if s == nil || len(s.Overrides) == 0 {
		return
	}
	for name, p := range nodes {
		if ov, ok := s.Overrides[name]; ok {
			applyLinkOverride(p, ov)
		}
	}
}

// WithOverride returns a copy of p with the override applied, for computing
// effective values without touching the stored node.
func (p *Proxy) WithOverride(ov LinkOverride) *Proxy {
	if p == nil {
		return nil
	}
	cp := *p
	// Identity policy is local-only. A subscription/published node may never
	// weaken it; only an explicit local LinkOverride can set the exception.
	cp.P2PIdentityOptional = nil
	applyLinkOverride(&cp, ov)
	return &cp
}

func applyLinkOverride(p *Proxy, ov LinkOverride) {
	if p == nil {
		return
	}
	if ov.P2P != nil {
		p.P2P = ov.P2P
	}
	if ov.P2PUDP != nil {
		p.P2PUDP = ov.P2PUDP
	}
	if ov.P2PIdentityOptional != nil {
		v := *ov.P2PIdentityOptional
		p.P2PIdentityOptional = &v
	}
	if ov.V2 != nil {
		p.V2 = *ov.V2
	}
	if ov.UDP != nil {
		p.UDP = ov.UDP
	}
}

// SyncOverrides drops overrides for nodes that no longer exist in the pool.
// It reports whether the map changed, so callers can persist the subscription.
func (s *Subscription) SyncOverrides() bool {
	s.SubMu.Lock()
	defer s.SubMu.Unlock()
	changed := false
	for name := range s.Overrides {
		if _, ok := s.SubProxies[name]; !ok {
			delete(s.Overrides, name)
			changed = true
		}
	}
	return changed
}

// SetNodeOverride stores one node's override in the map; nil or all-nil
// clears it. Persisting the subscription is the caller's job.
func (s *Subscription) SetNodeOverride(node string, ov *LinkOverride) {
	if ov == nil || ov.IsZero() {
		delete(s.Overrides, node)
		if len(s.Overrides) == 0 {
			s.Overrides = nil
		}
		return
	}
	if s.Overrides == nil {
		s.Overrides = make(map[string]LinkOverride)
	}
	s.Overrides[node] = *ov
}

// IsEnabled reports whether the subscription is enabled. Omitted or nil means enabled.
func (s *Subscription) IsEnabled() bool {
	if s == nil || s.Enabled == nil {
		return true
	}
	return *s.Enabled
}

// GroupMember identifies a single member of a ProxyGroup and its source.
// Manual members reference the global proxy namespace or another proxy group;
// subscription members reference the group-local subscription node pool. Keeping
// the source lets a manual proxy and a subscription node share the same name
// without shadowing each other inside the same group.
type GroupMember struct {
	Name             string
	FromSubscription bool // false = manual global proxy or group, true = selected subscription node
	IsGroup          bool // true = manual member is a nested proxy group
}

// HealthKey returns the key used in the group's health map. Subscription
// members are prefixed so that a subscription node and a manual proxy with the
// same name can have independent health states.
func (m GroupMember) HealthKey() string {
	if m.FromSubscription {
		return "sub:" + m.Name
	}
	return m.Name
}

type ProxyGroup struct {
	Name                 string   `yaml:"name" json:"name"`
	Enabled              *bool    `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Type                 string   `yaml:"type" json:"type"`
	Proxies              []string `yaml:"proxies" json:"proxies"`           // runtime flat names derived from Members (may contain duplicates when a name exists in both sources)
	ManualProxies        []string `yaml:"-" json:"manualProxies,omitempty"` // manually added member proxy names (persisted)
	HealthCheckURL       string   `yaml:"health-check-url" json:"health-check-url,omitempty"`
	HealthCheckInterval  *int     `yaml:"health-check-interval" json:"health-check-interval,omitempty"`
	HealthCheckTolerance *int     `yaml:"health-check-tolerance,omitempty" json:"health-check-tolerance,omitempty"` // best type: switch if latency difference exceeds this (ms)
	LBStrategy           string   `yaml:"lb-strategy,omitempty" json:"lb-strategy,omitempty"`                       // load-balance: round-robin (default) or consistent-hashing

	// Subscription names the subscription provider this group draws nodes from.
	// Selection and filter are per-group, so multiple groups can reference the
	// same subscription and choose different nodes.
	Subscription       string `yaml:"subscription,omitempty" json:"subscription,omitempty"`
	SubscriptionFilter string `yaml:"subscription-filter,omitempty" json:"subscription-filter,omitempty"`
	ActiveMember       string `yaml:"active-member,omitempty" json:"active-member,omitempty"`

	idx   int64        // for load-balance
	selMu sync.RWMutex `yaml:"-" json:"-"` // protects on-demand member computation
	// bestKey remembers the current best-group pick so selection can apply
	// health-check-tolerance hysteresis instead of flipping on every sample.
	bestMu  sync.Mutex `yaml:"-" json:"-"`
	bestKey string     `yaml:"-" json:"-"`

	ResolveProxy        func(name string) *Proxy        `yaml:"-" json:"-"`
	ResolveGroup        func(name string) *ProxyGroup   `yaml:"-" json:"-"`
	ResolveSubscription func(name string) *Subscription `yaml:"-" json:"-"`
}

// IsEnabled reports whether the group is enabled. Omitted or nil means enabled.
func (g *ProxyGroup) IsEnabled() bool {
	if g == nil || g.Enabled == nil {
		return true
	}
	return *g.Enabled
}

func (g *ProxyGroup) Init() error {
	switch g.Type {
	case GroupSelect, GroupLoadBalance, GroupBest, GroupFallback:
		// ok
	default:
		return fmt.Errorf("unsupported group type: %s", g.Type)
	}
	return nil
}

// Resolve looks up a proxy name for this group. Manual members are resolved in
// the global proxy namespace; selected subscription nodes are resolved in the
// group-local subscription pool. This keeps subscription nodes from leaking
// into the global proxy namespace and avoids collisions with manual proxies.
func (g *ProxyGroup) Resolve(name string) *Proxy {
	if name == "" {
		return nil
	}
	// Manual members of this group always resolve via the global proxy list.
	for _, m := range g.ManualProxies {
		if m == name {
			if g.ResolveProxy != nil {
				return g.ResolveProxy(name)
			}
			return nil
		}
	}
	// Otherwise, if the group references a subscription, resolve in its node pool.
	if g.ResolveSubscription != nil && g.Subscription != "" {
		if sub := g.ResolveSubscription(g.Subscription); sub != nil {
			sub.SubMu.RLock()
			if p, ok := sub.SubProxies[name]; ok {
				sub.SubMu.RUnlock()
				return p
			}
			sub.SubMu.RUnlock()
		}
	}
	// Fallback for direct global proxies that are not listed as manual members.
	if g.ResolveProxy != nil {
		return g.ResolveProxy(name)
	}
	return nil
}

// ResolveMember resolves a single group member according to its source.
// Group references (IsGroup) are not resolved here; Next()/NextWithVisited()
// handles nested groups so that a nil inner result can be skipped.
func (g *ProxyGroup) ResolveMember(m GroupMember) *Proxy {
	if m.IsGroup {
		return nil
	}
	if m.FromSubscription {
		if g.ResolveSubscription != nil && g.Subscription != "" {
			if sub := g.ResolveSubscription(g.Subscription); sub != nil {
				sub.SubMu.RLock()
				p := sub.SubProxies[m.Name]
				sub.SubMu.RUnlock()
				return p
			}
		}
		return nil
	}
	if g.ResolveProxy != nil {
		return g.ResolveProxy(m.Name)
	}
	return nil
}

// computeMembersLocked computes the runtime member list on-demand: selected
// subscription nodes first, then manual members. Subscription nodes are tried
// first so that manual proxies (e.g. DIRECT) act as fallback when all
// subscription nodes are unavailable. Names are NOT deduplicated so a manual
// proxy and a subscription node can share the same name and remain independent
// members. Caller must hold g.selMu.
func (g *ProxyGroup) computeMembersLocked() []GroupMember {
	var manualMembers []GroupMember
	for _, name := range g.ManualProxies {
		// Manual members may be individual proxies or nested proxy groups.
		// Skip disabled or missing entries so groups stay valid when a proxy
		// is disabled without removing it from every group's manual list.
		if g.ResolveProxy != nil && g.ResolveProxy(name) != nil {
			manualMembers = append(manualMembers, GroupMember{Name: name, FromSubscription: false})
			continue
		}
		if g.ResolveGroup != nil && g.ResolveGroup(name) != nil {
			manualMembers = append(manualMembers, GroupMember{Name: name, FromSubscription: false, IsGroup: true})
			continue
		}
	}

	var subMembers []GroupMember
	if g.Subscription != "" && g.ResolveSubscription != nil {
		if sub := g.ResolveSubscription(g.Subscription); sub != nil {
			names := g.subscriptionCandidatesLocked(sub)
			subMembers = make([]GroupMember, 0, len(names))
			for _, name := range names {
				subMembers = append(subMembers, GroupMember{Name: name, FromSubscription: true})
			}
		}
	}

	members := make([]GroupMember, 0, len(subMembers)+len(manualMembers))
	members = append(members, subMembers...)
	members = append(members, manualMembers...)
	return members
}

// computeManualMembersLocked computes only the manual members on-demand.
// Caller must hold g.selMu.
func (g *ProxyGroup) computeManualMembersLocked() []GroupMember {
	var manualMembers []GroupMember
	for _, name := range g.ManualProxies {
		if g.ResolveProxy != nil && g.ResolveProxy(name) != nil {
			manualMembers = append(manualMembers, GroupMember{Name: name, FromSubscription: false})
			continue
		}
		if g.ResolveGroup != nil && g.ResolveGroup(name) != nil {
			manualMembers = append(manualMembers, GroupMember{Name: name, FromSubscription: false, IsGroup: true})
			continue
		}
	}
	return manualMembers
}

// hasSubscriptionSelection reports whether the group is subscription-driven.
// A group is considered subscription-driven when it references a subscription,
// regardless of how many nodes are currently selected.
func (g *ProxyGroup) hasSubscriptionSelection() bool {
	return g.Subscription != ""
}

// activeMembersLocked returns the members that participate in the group-type
// selection logic. Selected subscription nodes are listed first, followed by
// manual members. This lets a manual proxy (e.g. DIRECT) act as fallback when
// all subscription nodes are unavailable.
// Caller must hold g.selMu (read or write).
func (g *ProxyGroup) activeMembersLocked() []GroupMember {
	return g.computeMembersLocked()
}

// GetMembers returns a snapshot of the current runtime member list.
func (g *ProxyGroup) GetMembers() []GroupMember {
	g.selMu.RLock()
	defer g.selMu.RUnlock()
	return g.computeMembersLocked()
}

// GetManualMembers returns a snapshot of the manual member list.
func (g *ProxyGroup) GetManualMembers() []GroupMember {
	g.selMu.RLock()
	defer g.selMu.RUnlock()
	return g.computeManualMembersLocked()
}

// GetActiveMember returns the currently configured active member for select
// groups. It may be empty if no explicit active member has been set.
func (g *ProxyGroup) GetActiveMember() string {
	g.selMu.RLock()
	defer g.selMu.RUnlock()
	return g.ActiveMember
}

// SetActiveMember sets the active member for a select group. The name must
// correspond to a current member; otherwise an error is returned.
//
// Detached DB copies (no resolver callbacks) cannot enumerate subscription
// nodes, so the membership check is skipped for them: rejecting every
// subscription-member name there would make the admin API unusable.
func (g *ProxyGroup) SetActiveMember(name string) error {
	g.selMu.Lock()
	defer g.selMu.Unlock()
	if name == "" {
		g.ActiveMember = ""
		return nil
	}
	if g.Subscription != "" && g.ResolveSubscription == nil {
		g.ActiveMember = name
		return nil
	}
	members := g.computeMembersLocked()
	found := false
	for _, m := range members {
		if m.Name == name {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("member %q not found in group %s", name, g.Name)
	}
	g.ActiveMember = name
	return nil
}

// SubscriptionCandidates returns the subscription node names that are available
// for this group, filtered by SubscriptionFilter. The filter is treated as a
// regular expression; if it fails to compile, it falls back to a case-insensitive
// substring match. The returned names are sorted.
func (g *ProxyGroup) SubscriptionCandidates() []string {
	if g.Subscription == "" || g.ResolveSubscription == nil {
		return nil
	}
	sub := g.ResolveSubscription(g.Subscription)
	if sub == nil {
		return nil
	}
	g.selMu.RLock()
	defer g.selMu.RUnlock()
	return g.subscriptionCandidatesLocked(sub)
}

// subscriptionCandidatesLocked returns the filtered, sorted candidate names from
// the provided subscription. Caller must hold g.selMu.
func (g *ProxyGroup) subscriptionCandidatesLocked(sub *Subscription) []string {
	var re *regexp.Regexp
	filter := strings.TrimSpace(g.SubscriptionFilter)
	if filter != "" {
		var err error
		re, err = regexp.Compile(filter)
		if err != nil {
			// Fall back to substring match on compile failure so a bad filter
			// does not break the group entirely.
			re = nil
		}
	}

	sub.SubMu.RLock()
	defer sub.SubMu.RUnlock()

	names := make([]string, 0, len(sub.SubProxies))
	for name := range sub.SubProxies {
		if filter == "" {
			names = append(names, name)
			continue
		}
		if re != nil {
			if re.MatchString(name) {
				names = append(names, name)
			}
		} else {
			if strings.Contains(strings.ToLower(name), strings.ToLower(filter)) {
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	return names
}

// Next returns the currently selected Proxy according to the group type.
// It is the entry point for nested group resolution and creates a fresh
// visited map to detect cycles.
func (g *ProxyGroup) Next() *Proxy {
	return g.NextWithVisited(make(map[string]bool))
}

// NextWithVisited returns the currently selected Proxy while tracking visited
// group names to prevent infinite recursion on cyclic group references.
// If the selected member is a nested group that returns nil, the next member
// is tried according to the group's selection type.
func (g *ProxyGroup) NextWithVisited(visited map[string]bool) *Proxy {
	if g.Name != "" {
		if visited[g.Name] {
			return nil
		}
		visited[g.Name] = true
	}

	g.selMu.RLock()
	members := g.activeMembersLocked()
	g.selMu.RUnlock()

	if len(members) == 0 {
		return nil
	}

	list := make([]GroupMember, len(members))
	copy(list, members)

	for len(list) > 0 {
		m := g.pickMember(list)
		if m.Name == "" {
			return nil
		}
		p := g.resolveMemberWithVisited(m, visited)
		if p != nil {
			return p
		}
		// Inner group returned nil; remove this member and keep looking.
		list = removeGroupMember(list, m)
	}
	return nil
}

// PickActiveMember returns the GroupMember that Next() would select before
// resolving nested groups. It is useful for admin UIs that need to highlight
// the active row. If the selected member is a nested group, the group member
// itself is returned as long as the inner group has a selectable member.
func (g *ProxyGroup) PickActiveMember() GroupMember {
	visited := make(map[string]bool)
	if g.Name != "" {
		if visited[g.Name] {
			return GroupMember{}
		}
		visited[g.Name] = true
	}

	g.selMu.RLock()
	members := g.activeMembersLocked()
	g.selMu.RUnlock()

	if len(members) == 0 {
		return GroupMember{}
	}

	list := make([]GroupMember, len(members))
	copy(list, members)

	for len(list) > 0 {
		m := g.pickMember(list)
		if m.Name == "" {
			return GroupMember{}
		}
		if m.IsGroup {
			if g.ResolveGroup != nil {
				if inner := g.ResolveGroup(m.Name); inner != nil {
					if inner.PickActiveMember().Name != "" {
						return m
					}
				}
			}
		} else {
			return m
		}
		// Inner group returned no selectable member; keep looking.
		list = removeGroupMember(list, m)
	}
	return GroupMember{}
}

// pickMember applies the group's selection strategy to the supplied member
// list. The list is assumed to be non-empty.
func (g *ProxyGroup) pickMember(list []GroupMember) GroupMember {
	switch g.Type {
	case GroupSelect:
		return g.nextSelectMember(list)
	case GroupLoadBalance:
		return g.nextRoundRobinAliveMember(list)
	case GroupBest:
		return g.nextByHealthMember(list)
	case GroupFallback:
		return g.nextFallbackMember(list)
	default:
		return list[0]
	}
}

// resolveMemberWithVisited resolves a single member. Nested groups are
// resolved recursively using the shared visited map.
func (g *ProxyGroup) resolveMemberWithVisited(m GroupMember, visited map[string]bool) *Proxy {
	if m.IsGroup {
		if g.ResolveGroup != nil {
			if inner := g.ResolveGroup(m.Name); inner != nil {
				return inner.NextWithVisited(visited)
			}
		}
		return nil
	}
	return g.ResolveMember(m)
}

func removeGroupMember(list []GroupMember, m GroupMember) []GroupMember {
	for i, x := range list {
		if x == m {
			return append(list[:i], list[i+1:]...)
		}
	}
	return list
}

// healthRegistry stores member health state outside the group configuration
// (D14). Key = group name, then GroupMember.HealthKey().
//
// Health is process-wide runtime state: it must not be persisted with the
// group config, must survive the group object being replaced by a config
// reload, and must disappear when the group or member is deleted.
type healthRegistry struct {
	mu     sync.RWMutex
	groups map[string]map[string]*healthStatus
}

var globalHealthRegistry = &healthRegistry{groups: make(map[string]map[string]*healthStatus)}

// bucketLocked returns (creating if needed) the per-group health bucket.
// Caller must hold the registry write lock.
func (r *healthRegistry) bucketLocked(group string) map[string]*healthStatus {
	if r.groups == nil {
		r.groups = make(map[string]map[string]*healthStatus)
	}
	b := r.groups[group]
	if b == nil {
		b = make(map[string]*healthStatus)
		r.groups[group] = b
	}
	return b
}

// DeleteGroupHealth drops every member's health state for a deleted group, so
// the registry does not accumulate entries for groups that no longer exist.
func DeleteGroupHealth(group string) {
	if group == "" {
		return
	}
	globalHealthRegistry.mu.Lock()
	delete(globalHealthRegistry.groups, group)
	globalHealthRegistry.mu.Unlock()
}

// DeleteMemberHealth drops one member's health state.
func DeleteMemberHealth(group, key string) {
	globalHealthRegistry.mu.Lock()
	if b := globalHealthRegistry.groups[group]; b != nil {
		delete(b, key)
	}
	globalHealthRegistry.mu.Unlock()
}

// HealthSnapshot returns a snapshot of the group's health check data.
// Each entry maps a member health key to its current health status.
func (g *ProxyGroup) HealthSnapshot() map[string]HealthInfo {
	globalHealthRegistry.mu.RLock()
	bucket := globalHealthRegistry.groups[g.Name]
	defer globalHealthRegistry.mu.RUnlock()
	result := make(map[string]HealthInfo, len(bucket))
	for key, hs := range bucket {
		result[key] = HealthInfo{
			Alive:         hs.alive,
			Latency:       hs.latency,
			SmoothLatency: hs.smoothLatency,
			Jitter:        hs.jitter,
			SuccessRate:   hs.successRate,
			CheckMode:     hs.checkMode,
			FailCount:     hs.failCount,
			LastCheck:     hs.lastCheck,
			LastError:     hs.lastError,
		}
	}
	return result
}

// HealthInfo is a public snapshot of a proxy's health status.
type HealthInfo struct {
	Alive   bool
	Latency time.Duration // most recent successful sample
	// SmoothLatency is the EWMA of successful samples and is what best-group
	// selection uses, so a single spike cannot reorder members.
	SmoothLatency time.Duration
	Jitter        time.Duration // EWMA of |latency - previous EWMA|
	SuccessRate   float64       // EWMA of check success (0..1)
	// CheckMode is "http" for a deep check through the proxy or "tcp" for a
	// port-only probe; an empty value means unknown/legacy.
	CheckMode string
	FailCount int
	LastCheck time.Time
	LastError string
}

// SummarizeHealth aggregates a group health snapshot for nested-group display:
// alive means at least one inner member passed its checks, latency is the best
// smooth latency among alive members, and checked reports whether any inner
// member has health data at all (so callers can show "unchecked" instead of
// falsely reporting dead).
func SummarizeHealth(snap map[string]HealthInfo) (alive bool, latency time.Duration, checked bool) {
	for _, h := range snap {
		if h.LastCheck.IsZero() {
			continue
		}
		checked = true
		if !h.Alive {
			continue
		}
		alive = true
		l := h.SmoothLatency
		if l <= 0 {
			l = h.Latency
		}
		if latency == 0 || (l > 0 && l < latency) {
			latency = l
		}
	}
	return alive, latency, checked
}

// nextSelectMember returns the active member for a select group. If the
// configured ActiveMember is not present in the member list (or is empty), the
// first member is returned. Health status is intentionally ignored so that the
// user's explicit selection is honored, matching the behavior of mainstream
// clients.
func (g *ProxyGroup) nextSelectMember(members []GroupMember) GroupMember {
	if g.ActiveMember != "" {
		for _, m := range members {
			if m.Name == g.ActiveMember {
				return m
			}
		}
	}
	if len(members) > 0 {
		return members[0]
	}
	return GroupMember{}
}

// nextRoundRobinAliveMember returns the next alive member in round-robin from
// the given list, skipping dead ones. If all members have been checked and are
// dead, returns a zero member so the caller can fall through to the next rule
// (e.g. MATCH, DIRECT).
func (g *ProxyGroup) nextRoundRobinAliveMember(members []GroupMember) GroupMember {
	count := len(members)
	if count == 0 {
		return GroupMember{}
	}
	globalHealthRegistry.mu.RLock()
	bucket := globalHealthRegistry.groups[g.Name]
	defer globalHealthRegistry.mu.RUnlock()

	// Try up to count times to find an alive one
	for i := 0; i < count; i++ {
		idx := atomic.AddInt64(&g.idx, 1) - 1
		m := members[idx%int64(count)]
		key := m.HealthKey()
		if h, ok := bucket[key]; ok {
			if h.alive {
				return m
			}
		} else {
			// no health data yet, assume healthy and return
			return m
		}
	}
	// all members have health data and all are dead
	return GroupMember{}
}

// nextByHealthMember returns the alive member with the lowest latency from the
// given list. If all members have been checked and are dead, returns a zero
// member so the caller can fall through to the next rule (e.g. MATCH, DIRECT).
func (g *ProxyGroup) nextByHealthMember(members []GroupMember) GroupMember {
	globalHealthRegistry.mu.RLock()
	bucket := globalHealthRegistry.groups[g.Name]

	var best GroupMember
	var bestScore time.Duration
	allChecked := true
	for _, m := range members {
		key := m.HealthKey()
		h, ok := bucket[key]
		if ok {
			if !h.alive {
				continue
			}
			score := h.score()
			if best.Name == "" || score < bestScore {
				best = m
				bestScore = score
			}
		} else {
			// no health data yet for this member
			allChecked = false
		}
	}
	if best.Name == "" {
		globalHealthRegistry.mu.RUnlock()
		// fallback: assume unchecked members are healthy and return the first one
		if !allChecked {
			for _, m := range members {
				if _, ok := bucket[m.HealthKey()]; !ok {
					return m
				}
			}
		}
		return GroupMember{}
	}

	// Hysteresis: keep the current best unless the challenger is better by more
	// than health-check-tolerance (ms). Without this, a single noisy sample
	// reorders the group on every check round.
	tolerance := time.Duration(0)
	if g.HealthCheckTolerance != nil && *g.HealthCheckTolerance > 0 {
		tolerance = time.Duration(*g.HealthCheckTolerance) * time.Millisecond
	}
	g.bestMu.Lock()
	defer g.bestMu.Unlock()
	chosen := best
	if g.bestKey != "" && g.bestKey != best.HealthKey() {
		if cur, ok := bucket[g.bestKey]; ok && cur.alive {
			if bestScore+tolerance >= cur.score() {
				for _, m := range members {
					if m.HealthKey() == g.bestKey {
						chosen = m
						break
					}
				}
			}
		}
	}
	g.bestKey = chosen.HealthKey()
	globalHealthRegistry.mu.RUnlock()
	return chosen
}

// nextFallbackMember implements Clash/Mihomo fallback semantics: the first
// member in priority order whose last probe succeeded. Members without health
// data yet are treated as available (cold start and disabled checks keep the
// primary usable); only an explicit failed probe in this process demotes it.
// All members unhealthy yields a zero member so the caller can fall through to
// the next rule.
func (g *ProxyGroup) nextFallbackMember(members []GroupMember) GroupMember {
	globalHealthRegistry.mu.RLock()
	bucket := globalHealthRegistry.groups[g.Name]
	defer globalHealthRegistry.mu.RUnlock()

	for _, m := range members {
		h, ok := bucket[m.HealthKey()]
		if !ok || h.alive {
			return m
		}
	}
	return GroupMember{}
}

// SetHealth records the result of a single health check. It uses consecutive
// sampling: a member is marked dead only after healthFailThreshold consecutive
// failures, and marked alive only after healthSuccessThreshold consecutive
// successes. The key must be GroupMember.HealthKey(). It returns true if the
// member's alive state actually changed.
func (g *ProxyGroup) SetHealth(key string, checkAlive bool, latency time.Duration, errs ...string) bool {
	return g.SetHealthObserved(key, checkAlive, latency, "", errs...)
}

// SetHealthObserved is SetHealth with the check kind ("http" deep check or "tcp"
// port-only probe) recorded for UI diagnostics.
func (g *ProxyGroup) SetHealthObserved(key string, checkAlive bool, latency time.Duration, mode string, errs ...string) bool {
	globalHealthRegistry.mu.Lock()
	defer globalHealthRegistry.mu.Unlock()

	bucket := globalHealthRegistry.bucketLocked(g.Name)
	h := bucket[key]
	isNew := false
	if h == nil {
		h = &healthStatus{}
		bucket[key] = h
		isNew = true
	}

	h.latency = latency
	h.observe(checkAlive, latency, mode)
	if checkAlive {
		h.lastError = ""
	} else if len(errs) > 0 {
		h.lastError = errs[0]
	}

	if checkAlive {
		h.successCount++
		h.failCount = 0
		if isNew || (!h.alive && h.successCount >= healthSuccessThreshold) {
			h.alive = true
			return true
		}
	} else {
		h.failCount++
		h.successCount = 0
		if isNew || (h.alive && h.failCount >= healthFailThreshold) {
			h.alive = false
			return true
		}
	}
	return false
}

// SetHealthImmediate sets the alive state directly, bypassing the consecutive-
// success/failure thresholds used by periodic automated checks. This is intended
// for explicit manual health tests where the user expects the result to be
// reflected immediately in dynamic subscription selection.
func (g *ProxyGroup) SetHealthImmediate(key string, alive bool, latency time.Duration, errs ...string) bool {
	return g.SetHealthImmediateObserved(key, alive, latency, "", errs...)
}

// SetHealthImmediateObserved is SetHealthImmediate with the check kind recorded.
func (g *ProxyGroup) SetHealthImmediateObserved(key string, alive bool, latency time.Duration, mode string, errs ...string) bool {
	globalHealthRegistry.mu.Lock()
	defer globalHealthRegistry.mu.Unlock()

	bucket := globalHealthRegistry.bucketLocked(g.Name)
	h := bucket[key]
	isNew := false
	if h == nil {
		h = &healthStatus{}
		bucket[key] = h
		isNew = true
	}

	changed := isNew || h.alive != alive
	h.latency = latency
	h.observe(alive, latency, mode)
	h.alive = alive
	if alive {
		h.lastError = ""
		h.successCount++
		h.failCount = 0
	} else {
		if len(errs) > 0 {
			h.lastError = errs[0]
		}
		h.failCount++
		h.successCount = 0
	}
	return changed
}

func (g *ProxyGroup) GetHealth(key string) *healthStatus {
	globalHealthRegistry.mu.RLock()
	defer globalHealthRegistry.mu.RUnlock()
	return globalHealthRegistry.groups[g.Name][key]
}

// GetHealthInfo returns a public snapshot of a member's health status.
func (g *ProxyGroup) GetHealthInfo(key string) HealthInfo {
	globalHealthRegistry.mu.RLock()
	defer globalHealthRegistry.mu.RUnlock()
	if hs, ok := globalHealthRegistry.groups[g.Name][key]; ok {
		return HealthInfo{
			Alive:         hs.alive,
			Latency:       hs.latency,
			SmoothLatency: hs.smoothLatency,
			Jitter:        hs.jitter,
			SuccessRate:   hs.successRate,
			CheckMode:     hs.checkMode,
			FailCount:     hs.failCount,
			LastCheck:     hs.lastCheck,
			LastError:     hs.lastError,
		}
	}
	return HealthInfo{}
}

func (h *healthStatus) IsAlive() bool {
	return h != nil && h.alive
}

// RemoveHealth deletes health status for the given member keys.
func (g *ProxyGroup) RemoveHealth(keys []string) {
	globalHealthRegistry.mu.Lock()
	defer globalHealthRegistry.mu.Unlock()
	bucket := globalHealthRegistry.groups[g.Name]
	for _, key := range keys {
		delete(bucket, key)
	}
}

// CopyHealthFrom moves health data from another group object with the same name
// (registry is keyed by name, so the common case needs no work). When the names
// differ the source bucket is copied over, deep-copying the status values so the
// two groups never share mutable state.
func (g *ProxyGroup) CopyHealthFrom(other *ProxyGroup) {
	if other == nil || other.Name == g.Name {
		return
	}
	globalHealthRegistry.mu.Lock()
	defer globalHealthRegistry.mu.Unlock()
	src := globalHealthRegistry.groups[other.Name]
	if len(src) == 0 {
		return
	}
	bucket := globalHealthRegistry.bucketLocked(g.Name)
	for k, v := range src {
		cp := *v
		bucket[k] = &cp
	}
}

// ========== Resolver ==========

type Resolver struct {
	Name    string `yaml:"name" json:"name"`
	Enabled *bool  `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// Proto restricts the resolver to one protocol: "tcp", "udp", or ""
	// (empty) to match both.
	Proto   string `yaml:"proto,omitempty" json:"proto,omitempty"`
	SrcHost string `yaml:"src-host" json:"src-host"`
	SrcPort int    `yaml:"src-port" json:"src-port"`
	DstHost string `yaml:"dst-host" json:"dst-host"`
	DstPort int    `yaml:"dst-port" json:"dst-port"`
	// SrcRelative treats SrcHost as a single label and matches
	// "<SrcHost>.<local node-id>.phn" instead, so the config survives local
	// node-id changes. Requires the mesh section with node-id set.
	SrcRelative bool `yaml:"src-relative,omitempty" json:"src-relative,omitempty"`

	// SrcFull is the expanded match domain for SrcRelative resolvers,
	// recomputed on every Init().
	SrcFull string
}

// EffectiveSrcHost returns the host this resolver matches: the expanded
// "<label>.<node-id>.phn" domain when SrcRelative is set, otherwise SrcHost.
func (r *Resolver) EffectiveSrcHost() string {
	if r.SrcRelative && r.SrcFull != "" {
		return r.SrcFull
	}
	return r.SrcHost
}

// IsEnabled reports whether the resolver is enabled. Omitted or nil means enabled.
func (r *Resolver) IsEnabled() bool {
	if r == nil || r.Enabled == nil {
		return true
	}
	return *r.Enabled
}

// ========== RateLimiter ==========

type RateLimiter struct {
	Name           string
	bytesPerSecond int64
	mu             sync.Mutex
	nextSendTimeNs int64
}

func NewRateLimiter(name string, bytesPerSecond int64) *RateLimiter {
	return &RateLimiter{
		Name:           name,
		bytesPerSecond: bytesPerSecond,
		nextSendTimeNs: time.Now().UnixNano(),
	}
}

func (r *RateLimiter) Schedule(bytes int) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.bytesPerSecond <= 0 {
		return 0
	}

	now := time.Now().UnixNano()
	sendTime := now
	if r.nextSendTimeNs > now {
		sendTime = r.nextSendTimeNs
	}
	duration := int64(bytes) * 1_000_000_000 / r.bytesPerSecond
	r.nextSendTimeNs = sendTime + duration

	delay := sendTime - now
	if delay < 0 {
		delay = 0
	}
	return time.Duration(delay)
}

// ========== Matcher (Mather in Java) ==========

// AddrRequest represents a destination address request
type AddrRequest struct {
	DstAddr string
	DstPort int
	// CmdType: "CONNECT" or "BIND"
	CmdType string
	// Proto: "tcp" or "udp". Empty means unspecified (proto-filtered
	// resolvers are skipped only when both sides are known and differ).
	Proto string
}

// NewConnectRequest creates a CONNECT request. proto is "tcp" or "udp".
func NewConnectRequest(proto, dstAddr string, dstPort int) *AddrRequest {
	return &AddrRequest{DstAddr: dstAddr, DstPort: dstPort, CmdType: "CONNECT", Proto: proto}
}

type Matcher interface {
	Match(request *AddrRequest, mapping *Mapping) string
}

// TimeRange represents a daily time window. Both startMin and endMin are
// minutes since midnight. When startMin <= endMin the range is within one day;
// when startMin > endMin it wraps around midnight (e.g. 22:00-08:00).
// A zero value means "always match".
type TimeRange struct {
	StartMin int
	EndMin   int
}

// Rule 是结构化的规则对象
type Rule struct {
	Type        string     // DOMAIN, DOMAIN-SUFFIX, IP-CIDR, MATCH 等
	Pattern     string     // 匹配模式
	ProxyName   string     // 目标代理名称
	MappingName string     // 可选映射名称
	TimeRange   *TimeRange // 可选时间范围
	// Enabled is the structured form of the old "//" comment-prefix convention
	// (D15). Parsing a commented rule yields Enabled=false; the prefix is no
	// longer the source of truth for reference checks.
	Enabled bool
	// Raw is the original rule text as stored, used by connection logs and the
	// rule tester to show which rule actually matched.
	Raw string
}

func (tr TimeRange) Matches(nowMin int) bool {
	if tr.StartMin == 0 && tr.EndMin == 0 {
		return true
	}
	if tr.StartMin <= tr.EndMin {
		return nowMin >= tr.StartMin && nowMin < tr.EndMin
	}
	return nowMin >= tr.StartMin || nowMin < tr.EndMin
}

func (tr TimeRange) String() string {
	if tr.StartMin == 0 && tr.EndMin == 0 {
		return ""
	}
	startH := tr.StartMin / 60
	startM := tr.StartMin % 60
	endH := tr.EndMin / 60
	endM := tr.EndMin % 60
	return fmt.Sprintf("%02d:%02d-%02d:%02d", startH, startM, endH, endM)
}

func parseHM(s string) int {
	parts := strings.SplitN(strings.TrimSpace(s), ":", 2)
	if len(parts) != 2 {
		return -1
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return -1
	}
	return h*60 + m
}

func parseTimeRange(s string) TimeRange {
	parts := strings.SplitN(s, "-", 2)
	if len(parts) != 2 {
		return TimeRange{}
	}
	start := parseHM(parts[0])
	end := parseHM(parts[1])
	if start < 0 || end < 0 {
		return TimeRange{}
	}
	return TimeRange{StartMin: start, EndMin: end}
}

// ParseProxyName splits "PROXY[#MAPPING][@HH:MM-HH:MM]" into its components.
// The # and @ delimiters may appear in any order.
func ParseProxyName(proxyName string) (name, mapping string, tr TimeRange) {
	remaining := proxyName
	for {
		atIdx := strings.Index(remaining, "@")
		hashIdx := strings.Index(remaining, "#")
		if atIdx < 0 && hashIdx < 0 {
			break
		}
		// Process the first delimiter we find (@ or #)
		if atIdx >= 0 && (hashIdx < 0 || atIdx < hashIdx) {
			// @ comes first, extract time range
			tr = parseTimeRange(remaining[atIdx+1:])
			remaining = remaining[:atIdx]
		} else {
			// # comes first, extract mapping
			mappingPart := remaining[hashIdx+1:]
			remaining = remaining[:hashIdx]
			// Check if the mapping part contains @ for time range
			if atIdxInMapping := strings.Index(mappingPart, "@"); atIdxInMapping >= 0 {
				tr = parseTimeRange(mappingPart[atIdxInMapping+1:])
				mapping = mappingPart[:atIdxInMapping]
			} else {
				mapping = mappingPart
			}
		}
	}
	return remaining, mapping, tr
}

// DomainSuffixMatcher matches a host equal to the suffix or ending with
// ".suffix". Compared case-insensitively on a label boundary, so
// "evilexample.com" does NOT match the suffix "example.com" (D15).
type DomainSuffixMatcher struct {
	proxyName    string
	domainSuffix string
	mappingName  string
}

func NewDomainSuffixMatcher(name, mapping, domainSuffix string) *DomainSuffixMatcher {
	return &DomainSuffixMatcher{
		proxyName:    name,
		domainSuffix: strings.ToLower(strings.TrimSpace(domainSuffix)),
		mappingName:  mapping,
	}
}

func (m *DomainSuffixMatcher) Match(req *AddrRequest, mapping *Mapping) string {
	host := strings.ToLower(req.DstAddr)
	if m.domainSuffix == "" {
		return ""
	}
	if host == m.domainSuffix || strings.HasSuffix(host, "."+m.domainSuffix) {
		if m.mappingName == "" || (mapping != nil && m.mappingName == mapping.Name) {
			return m.proxyName
		}
	}
	return ""
}

// DomainMatcher matches the host exactly (case-insensitive). DOMAIN rules were
// previously unsupported and silently dropped (D15).
type DomainMatcher struct {
	proxyName   string
	domain      string
	mappingName string
}

func NewDomainMatcher(name, mapping, domain string) *DomainMatcher {
	return &DomainMatcher{
		proxyName:   name,
		domain:      strings.ToLower(strings.TrimSpace(domain)),
		mappingName: mapping,
	}
}

func (m *DomainMatcher) Match(req *AddrRequest, mapping *Mapping) string {
	if m.domain == "" || !strings.EqualFold(req.DstAddr, m.domain) {
		return ""
	}
	if m.mappingName == "" || (mapping != nil && m.mappingName == mapping.Name) {
		return m.proxyName
	}
	return ""
}

func (m *DomainMatcher) ProxyName() string   { return m.proxyName }
func (m *DomainMatcher) MappingName() string { return m.mappingName }

// IpCidrMatcher matches a destination IP inside a CIDR. Invalid CIDRs (and
// non-IP destinations) never match — the old behaviour silently degraded a
// malformed rule into something that matched unrelated traffic (D15).
type IpCidrMatcher struct {
	proxyName   string
	net         *net.IPNet
	mappingName string
}

func NewIpCidMatcher(name, mapping, cidr string) *IpCidrMatcher {
	_, ipnet, err := net.ParseCIDR(strings.TrimSpace(cidr))
	if err != nil {
		return &IpCidrMatcher{proxyName: name, mappingName: mapping}
	}
	return &IpCidrMatcher{proxyName: name, net: ipnet, mappingName: mapping}
}

func (m *IpCidrMatcher) Match(req *AddrRequest, mapping *Mapping) string {
	if m.net == nil {
		return ""
	}
	ip := net.ParseIP(req.DstAddr)
	if ip == nil || !m.net.Contains(ip) {
		return ""
	}
	if m.mappingName == "" || (mapping != nil && m.mappingName == mapping.Name) {
		return m.proxyName
	}
	return ""
}

// MatchAllMatcher (MATCH rule)
type MatchAllMatcher struct {
	proxyName   string
	mappingName string
}

func NewMatchAllMatcher(name, mapping string) *MatchAllMatcher {
	return &MatchAllMatcher{
		proxyName:   name,
		mappingName: mapping,
	}
}

func (m *MatchAllMatcher) Match(req *AddrRequest, mapping *Mapping) string {
	if m.mappingName == "" || (mapping != nil && m.mappingName == mapping.Name) {
		return m.proxyName
	}
	return ""
}

func (m *MatchAllMatcher) ProxyName() string   { return m.proxyName }
func (m *MatchAllMatcher) MappingName() string { return m.mappingName }

// Default UDP ephemeral port range (IANA dynamic ports: 49152-65535)
const (
	DefaultUDPPortMin = 49152
	DefaultUDPPortMax = 65535
)

// MatchResult holds the result of a rule match
type MatchResult struct {
	ProxyName   string
	ActualProxy string // Actual proxy used after group resolution
	Mapping     string
	TimeRange   string
	Rule        string
}

// AdminConfig holds web admin settings.
type AdminConfig struct {
	Enabled     bool   `yaml:"enabled"`
	Addr        string `yaml:"addr"`
	Token       string `yaml:"token"`
	AuthEnabled bool   `yaml:"auth-enabled"`
	Username    string `yaml:"username"`
	Password    string `yaml:"password"`
	PublicKey   string `yaml:"public-key,omitempty"` // PEM-encoded RSA/ECDSA public key for signature auth
	TLSCert     string `yaml:"tls-cert,omitempty"`   // File path to TLS certificate (PEM). If empty, uses state/tls-cert (auto-generated)
	TLSKey      string `yaml:"tls-key,omitempty"`    // File path to TLS private key (PEM). If empty, uses state/tls-key (auto-generated)
	ClientCA    string `yaml:"client-ca,omitempty"`  // File path to CA certificate for mTLS client verification (PEM)
	MeshOnly    bool   `yaml:"mesh-only,omitempty"`  // Only accessible via mesh network, no network listener

	// Package upload/publish (admin console binary deployment).
	// PackageUploadMaxMB caps uploaded package size; 0 means default (100MB).
	PackageUploadMaxMB int `yaml:"package-upload-max-mb,omitempty"`
}

// ReverseConfig holds configuration for running as a reverse client.
type ReverseConfig struct {
	Enabled           bool   `yaml:"enabled" json:"enabled"`
	Name              string `yaml:"name,omitempty" json:"name,omitempty"`
	Seq               int    `yaml:"seq,omitempty" json:"seq,omitempty"`
	RegistryProxy     string `yaml:"registry-proxy" json:"registry-proxy"`
	PreferredPort     int    `yaml:"preferred-port" json:"preferred-port"`
	TargetAddress     string `yaml:"target-address" json:"target-address"`
	ReconnectInterval int    `yaml:"reconnect-interval" json:"reconnect-interval"`
	RegistryUser      string `yaml:"registry-user,omitempty" json:"registry-user,omitempty"`
	RegistryPassword  string `yaml:"registry-password,omitempty" json:"registry-password,omitempty"`
	RegistrySNI       string `yaml:"registry-sni,omitempty" json:"registry-sni,omitempty"`
	ListenerProto     string `yaml:"listener-proto,omitempty" json:"listener-proto,omitempty"`
	ListenerUser      string `yaml:"listener-user,omitempty" json:"listener-user,omitempty"`
	ListenerPassword  string `yaml:"listener-password,omitempty" json:"listener-password,omitempty"`
	ListenerSNI       string `yaml:"listener-sni,omitempty" json:"listener-sni,omitempty"`
	DirectDstHost     string `yaml:"direct-dst-host,omitempty" json:"direct-dst-host,omitempty"`
	DirectDstPort     int    `yaml:"direct-dst-port,omitempty" json:"direct-dst-port,omitempty"`
	SkipCertVerify    bool   `yaml:"skip-cert-verify,omitempty" json:"skip-cert-verify,omitempty"`
	// LastError holds the most recent reverse client registration error so the
	// admin UI can surface it instead of showing "waiting for port" forever.
	LastError string `yaml:"-" json:"lastError,omitempty"`
	// AssignedPort is the actual port allocated by the registry after a
	// successful reverse registration. It is informational only and is updated
	// by the reverse client at runtime.
	AssignedPort int `yaml:"-" json:"assignedPort,omitempty"`
}

// DHCPConfig holds DHCP server settings for bypass gateway mode.
// Only effective when bypass-gateway is enabled.
type DHCPStaticBinding struct {
	ID       string `yaml:"id,omitempty" json:"id,omitempty"`
	MAC      string `yaml:"mac" json:"mac"`
	IP       string `yaml:"ip" json:"ip"`
	Hostname string `yaml:"hostname,omitempty" json:"hostname,omitempty"`
}

type DHCPConfig struct {
	Enabled        *bool               `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Interface      string              `yaml:"interface,omitempty" json:"interface,omitempty"`
	PoolStart      string              `yaml:"pool-start,omitempty" json:"pool-start,omitempty"`
	PoolEnd        string              `yaml:"pool-end,omitempty" json:"pool-end,omitempty"`
	LeaseTime      string              `yaml:"lease-time,omitempty" json:"lease-time,omitempty"`
	StaticBindings []DHCPStaticBinding `yaml:"static-bindings,omitempty" json:"static-bindings,omitempty"`
}

// LeaseDuration returns the lease duration, defaulting to 24h if not configured
// or if the value cannot be parsed.
func (d *DHCPConfig) LeaseDuration() time.Duration {
	if d == nil || d.LeaseTime == "" {
		return 24 * time.Hour
	}
	dur, err := time.ParseDuration(d.LeaseTime)
	if err != nil || dur <= 0 {
		return 24 * time.Hour
	}
	return dur
}

// TUNConfig holds TUN traffic interception settings.
type TUNConfig struct {
	Enabled          *bool       `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	BypassGateway    *bool       `yaml:"bypass-gateway,omitempty" json:"bypass-gateway,omitempty"`
	DHCP             *DHCPConfig `yaml:"dhcp,omitempty" json:"dhcp,omitempty"`
	DirectNameserver []string    `yaml:"direct-nameserver,omitempty" json:"direct-nameserver,omitempty"`
}

// IsEnabled reports whether TUN is enabled. Omitted or nil means disabled
// (TUN must be explicitly enabled in the configuration).
func (t *TUNConfig) IsEnabled() bool {
	if t == nil || t.Enabled == nil {
		return false
	}
	return *t.Enabled
}

// IsBypassGateway reports whether bypass gateway mode is enabled.
// When enabled, TUN setup modifies rp_filter, ip_forward, and adds iptables
// FORWARD rules to allow LAN clients to route traffic through the TUN interface.
// Omitted or nil means disabled.
func (t *TUNConfig) IsBypassGateway() bool {
	if t == nil || t.BypassGateway == nil {
		return false
	}
	return *t.BypassGateway
}

// IsDHCPEnabled reports whether the built-in DHCP server is enabled.
// Only effective when bypass-gateway is also enabled.
// Omitted or nil means disabled.
func (t *TUNConfig) IsDHCPEnabled() bool {
	if t == nil || t.DHCP == nil || t.DHCP.Enabled == nil {
		return false
	}
	return *t.DHCP.Enabled
}

// DHCPStaticBindings returns the configured DHCP static bindings, or nil.
func (t *TUNConfig) DHCPStaticBindings() []DHCPStaticBinding {
	if t == nil || t.DHCP == nil {
		return nil
	}
	return t.DHCP.StaticBindings
}

// DirectNameserverList returns the configured DNS servers for DIRECT connection
// resolution, or nil if none are configured.
func (t *TUNConfig) DirectNameserverList() []string {
	if t == nil {
		return nil
	}
	return t.DirectNameserver
}

// MeshTCPKeepalive holds TCP keepalive settings for mesh connections.
type MeshTCPKeepalive struct {
	Idle     int `yaml:"idle" json:"idle"`         // Idle time before sending probes (seconds), default 30
	Interval int `yaml:"interval" json:"interval"` // Interval between probes (seconds), default 10
	Count    int `yaml:"count" json:"count"`       // Number of probes before giving up, default 3
}

// GetIdle returns the idle time with default fallback.
func (k *MeshTCPKeepalive) GetIdle() int {
	if k == nil || k.Idle <= 0 {
		return 30
	}
	return k.Idle
}

// GetInterval returns the probe interval with default fallback.
func (k *MeshTCPKeepalive) GetInterval() int {
	if k == nil || k.Interval <= 0 {
		return 10
	}
	return k.Interval
}

// GetCount returns the probe count with default fallback.
func (k *MeshTCPKeepalive) GetCount() int {
	if k == nil || k.Count <= 0 {
		return 3
	}
	return k.Count
}

// MeshConfig holds mesh overlay network settings.
type MeshConfig struct {
	// NodeID 已废弃（docs/plans/mesh-node-identity-pki-design.md D3）：
	// nodeID 唯一来源是身份证书 CN（identity/）。字段仅为 optional 混跑期
	// 回落与首次向导保留；身份部署后运行时忽略残留值并告警，改名走换证流程。
	NodeID          string   `yaml:"node-id,omitempty" json:"node-id,omitempty"`
	IdentityMode    string   `yaml:"identity-mode,omitempty" json:"identity-mode,omitempty"`         // optional（缺省）| required
	PolicyMode      string   `yaml:"policy-mode,omitempty" json:"policy-mode,omitempty"`             // 授权策略：optional（缺省）| required
	P2PIdentityMode string   `yaml:"p2p-identity-mode,omitempty" json:"p2p-identity-mode,omitempty"` // 链路 mTLS 节点级基线：optional（迁移期缺省）| required
	E2EMode         string   `yaml:"e2e-mode,omitempty" json:"e2e-mode,omitempty"`                   // E2E 数据面：off（缺省）| optional | required
	GossipInterval  int      `yaml:"gossip-interval,omitempty" json:"gossip-interval,omitempty"`     // LSDB 兜底全量周期秒（缺省 60）；LSA TTL=3×
	Network         string   `yaml:"network,omitempty" json:"network,omitempty"`                     // Overall mesh network (e.g., "100.0.0.0/8"), default "100.0.0.0/8"
	Subnet          string   `yaml:"subnet,omitempty" json:"subnet,omitempty"`                       // This node's subnet (e.g., "100.0.0.0/16")
	DomainSuffixes  []string `yaml:"domain-suffixes,omitempty" json:"domain-suffixes,omitempty"`     // Advertised domain suffixes (dynamic, via gossip)
	Advertise       []string `yaml:"advertise,omitempty" json:"advertise,omitempty"`                 // Advertised IP CIDRs (dynamic, via gossip)
	AdvertiseIDs    []uint64 `yaml:"advertise-ids,omitempty" json:"advertise-ids,omitempty"`         // Stable admin IDs for Advertise (local only)
	DomainSuffixIDs []uint64 `yaml:"domain-suffix-ids,omitempty" json:"domain-suffix-ids,omitempty"` // Stable admin IDs for DomainSuffixes (local only)
	// DisabledAdvertiseIDs parks prefix-route entries: they stay stored (so the
	// operator can re-enable or edit them) but are excluded from gossip, from
	// local egress selection and from the console's route trees.
	DisabledAdvertiseIDs []uint64 `yaml:"disabled-advertise-ids,omitempty" json:"disabled-advertise-ids,omitempty"`
	// DisabledDomainSuffixIDs is the domain-route counterpart.
	DisabledDomainSuffixIDs []uint64 `yaml:"disabled-domain-suffix-ids,omitempty" json:"disabled-domain-suffix-ids,omitempty"`
	// RoutesDisabled is the master switch: when true, this node advertises
	// neither prefix routes nor domain routes, regardless of the per-entry
	// state. Entry-level config (and the disabled markers) are preserved so
	// flipping it back restores exactly the previous selection.
	RoutesDisabled       bool                     `yaml:"routes-disabled,omitempty" json:"routes-disabled,omitempty"`
	NextMeshEntryID      uint64                   `yaml:"next-mesh-entry-id,omitempty" json:"next-mesh-entry-id,omitempty"`         // Monotonic ID allocator
	StaticRoutes         []MeshStaticRoute        `yaml:"static-routes,omitempty" json:"static-routes,omitempty"`                   // Static IPIP routes by IP CIDR
	StaticDomainSuffixes []MeshStaticDomainSuffix `yaml:"static-domain-suffixes,omitempty" json:"static-domain-suffixes,omitempty"` // Static IPIP routes by domain suffix
	TCPKeepalive         *MeshTCPKeepalive        `yaml:"tcp-keepalive,omitempty" json:"tcp-keepalive,omitempty"`                   // TCP keepalive settings
	ForwardingTrace      bool                     `yaml:"forwarding-trace,omitempty" json:"forwarding-trace,omitempty"`             // Cross-layer forwarding diagnostics
	HTunnel              *HTunnelConfig           `yaml:"htunnel,omitempty" json:"htunnel,omitempty"`                               // h_tunnel mesh channel tuning (nil = defaults)
}

// 身份强制模式（设计 §10 混跑三步走）。
const (
	IdentityModeOptional = "optional" // 混跑：可验者验之，不可验者明示（unverified）
	IdentityModeRequired = "required" // 强制：无身份拒绝入网，无签名 LSA 不进路由表
)

// GetIdentityMode 归一化身份模式；未知值按 optional 处理。
func (m *MeshConfig) GetIdentityMode() string {
	if m != nil && m.IdentityMode == IdentityModeRequired {
		return IdentityModeRequired
	}
	return IdentityModeOptional
}

// 授权策略模式（设计 §8.1 三平面）：optional 下“有策略就执行、无条目不放行
// 路由”；required 下策略缺失/无条目直接拒绝拓扑 LSA。
const (
	PolicyModeOptional = IdentityModeOptional
	PolicyModeRequired = IdentityModeRequired
)

// GetPolicyMode 归一化授权策略模式；未知值按 optional 处理。
func (m *MeshConfig) GetPolicyMode() string {
	if m != nil && strings.EqualFold(m.PolicyMode, PolicyModeRequired) {
		return PolicyModeRequired
	}
	return PolicyModeOptional
}

// GetP2PIdentityMode 归一化 P2P 链路认证的节点级基线。
func (m *MeshConfig) GetP2PIdentityMode() string {
	if m != nil && strings.EqualFold(m.P2PIdentityMode, IdentityModeRequired) {
		return IdentityModeRequired
	}
	return IdentityModeOptional
}

// GetP2PIdentityOptionalDefault reports the fallback for links without an
// explicit p2p-identity-optional value.
func (m *MeshConfig) GetP2PIdentityOptionalDefault() bool {
	return m.GetP2PIdentityMode() != IdentityModeRequired
}

// E2E 数据面模式（docs/plans/e2e-data-plane-design.md §9）。
const (
	E2EModeOff      = "off"      // 关闭：仅 legacy 明文交付（回滚/未部署）
	E2EModeOptional = "optional" // 开启：无会话时回退明文（灰度）
	E2EModeRequired = "required" // 开启且 fail-closed：无会话/无法映射即丢
)

// GetE2EMode 归一化 E2E 模式。空值与 off 都表示关闭；未知值按 required
// 处理（安全模式 fail-closed，配置错误不能静默降级为明文）。
func (m *MeshConfig) GetE2EMode() string {
	if m == nil {
		return E2EModeOff
	}
	return normalizeE2EMode(m.E2EMode)
}

func normalizeE2EMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case E2EModeRequired:
		return E2EModeRequired
	case E2EModeOptional:
		return E2EModeOptional
	case "", E2EModeOff, "0":
		return E2EModeOff
	default:
		return E2EModeRequired
	}
}

// ResolveE2EMode 决定启动时的有效模式与来源：
//  1. MeshConfig.e2e-mode 已显式配置 → 以 DB 为准（source=db）；
//  2. 否则使用旧 env/标记文件的一次性迁移值（source=legacy）；
//  3. 否则 identity 已部署 → required（fail-closed 缺省），未部署 → off。
func (m *MeshConfig) ResolveE2EMode(legacyMode string, identityDeployed bool) (mode, source string) {
	if m != nil && strings.TrimSpace(m.E2EMode) != "" {
		return m.GetE2EMode(), "db"
	}
	if strings.TrimSpace(legacyMode) != "" {
		return normalizeE2EMode(legacyMode), "legacy"
	}
	if identityDeployed {
		return E2EModeRequired, "default"
	}
	return E2EModeOff, "default"
}

// GetGossipInterval LSDB 兜底全量周期（秒）：缺省 60，钳制 [15, 600]。
func (m *MeshConfig) GetGossipInterval() int {
	v := 60
	if m != nil && m.GossipInterval > 0 {
		v = m.GossipInterval
	}
	if v < 15 {
		v = 15
	}
	if v > 600 {
		v = 600
	}
	return v
}

var activeHTunnel atomic.Pointer[HTunnelConfig]

// SetHTunnel publishes the process-wide h_tunnel config (nil = defaults).
func SetHTunnel(c *HTunnelConfig) { activeHTunnel.Store(c) }

// HTunnel returns the current h_tunnel config; nil means defaults.
func HTunnel() *HTunnelConfig { return activeHTunnel.Load() }

// HTunnelConfig holds h_tunnel transport optimization settings (v0.2.0)
type HTunnelConfig struct {
	// Connection pool size per mesh channel (default 8)
	PoolSize int `yaml:"pool-size,omitempty" json:"pool-size,omitempty"`

	// Fixed GET long-poll count (default 2)
	GETSlots int `yaml:"get-slots,omitempty" json:"get-slots,omitempty"`

	// Max frame batch size in bytes (default 512KB)
	MaxBatchSize int `yaml:"max-batch-size,omitempty" json:"max-batch-size,omitempty"`

	// Heartbeat interval (default 30s)
	HeartbeatInterval int `yaml:"heartbeat-interval,omitempty" json:"heartbeat-interval,omitempty"` // seconds

	// GET wait time range (seconds)
	MinWaitTime     int `yaml:"min-wait-time,omitempty" json:"min-wait-time,omitempty"`         // default 1s
	MaxWaitTime     int `yaml:"max-wait-time,omitempty" json:"max-wait-time,omitempty"`         // default 30s
	DefaultWaitTime int `yaml:"default-wait-time,omitempty" json:"default-wait-time,omitempty"` // default 5s
}

// GetPoolSize returns the connection pool size with default fallback.
func (c *HTunnelConfig) GetPoolSize() int {
	if c == nil || c.PoolSize <= 0 {
		return 16
	}
	return c.PoolSize
}

// GetGETSlots returns the fixed GET count with default fallback.
func (c *HTunnelConfig) GetGETSlots() int {
	if c == nil || c.GETSlots <= 0 {
		return 2
	}
	return c.GETSlots
}

// GetMaxBatchSize returns the max batch size with default fallback.
func (c *HTunnelConfig) GetMaxBatchSize() int {
	if c == nil || c.MaxBatchSize <= 0 {
		return 512 * 1024 // 512KB
	}
	return c.MaxBatchSize
}

// GetHeartbeatInterval returns the heartbeat interval with default fallback.
func (c *HTunnelConfig) GetHeartbeatInterval() time.Duration {
	if c == nil || c.HeartbeatInterval <= 0 {
		return 30 * time.Second
	}
	return time.Duration(c.HeartbeatInterval) * time.Second
}

// GetWaitTimeRange returns the wait time range with default fallbacks.
func (c *HTunnelConfig) GetWaitTimeRange() (min, max, def time.Duration) {
	minWait := 1 * time.Second
	maxWait := 30 * time.Second
	defWait := 5 * time.Second

	if c != nil {
		if c.MinWaitTime > 0 {
			minWait = time.Duration(c.MinWaitTime) * time.Second
		}
		if c.MaxWaitTime > 0 {
			maxWait = time.Duration(c.MaxWaitTime) * time.Second
		}
		if c.DefaultWaitTime > 0 {
			defWait = time.Duration(c.DefaultWaitTime) * time.Second
		}
	}

	return minWait, maxWait, defWait
}

// MeshStaticRoute defines a static IPIP route through specific mesh node(s).
// Static routes are local policy only: they are never gossiped; the local node
// uses them to actively forward matching traffic to the listed egress nodes.
type MeshStaticRoute struct {
	ID       uint64   `yaml:"id,omitempty" json:"id,omitempty"`             // Local admin ID (stable across edits)
	Prefix   string   `yaml:"prefix" json:"prefix"`                         // Destination CIDR (e.g., "10.0.0.0/8")
	NodeIDs  []string `yaml:"node-ids" json:"node-ids"`                     // Egress node IDs (e.g., ["qg", "vm"])
	Disabled bool     `yaml:"disabled,omitempty" json:"disabled,omitempty"` // Parked: kept in config, not applied
}

// MeshStaticDomainSuffix defines a static IPIP route for domain suffixes.
// Same local-policy semantics as MeshStaticRoute.
type MeshStaticDomainSuffix struct {
	ID       uint64   `yaml:"id,omitempty" json:"id,omitempty"`             // Local admin ID (stable across edits)
	Suffix   string   `yaml:"suffix" json:"suffix"`                         // Domain suffix (e.g., "internal.company.com")
	NodeIDs  []string `yaml:"node-ids" json:"node-ids"`                     // Egress node IDs (e.g., ["vm", "gg"])
	Disabled bool     `yaml:"disabled,omitempty" json:"disabled,omitempty"` // Parked: kept in config, not applied
}

// IsEnabled reports whether mesh networking is configured.
// Mesh is always enabled when MeshConfig exists (no enabled switch).
func (m *MeshConfig) IsEnabled() bool {
	return m != nil
}

// GetAdvertise returns the list of prefixes this node advertises.
func (m *MeshConfig) GetAdvertise() []string {
	if m == nil {
		return nil
	}
	return m.Advertise
}

// GetSubnet returns the mesh subnet for this node (e.g., "100.64.0.0/20").
func (m *MeshConfig) GetSubnet() string {
	if m == nil {
		return ""
	}
	return m.Subnet
}

// GetNetwork returns the overall mesh network range (e.g., "100.0.0.0/8").
// Defaults to "100.0.0.0/8" for large-scale mesh deployments.
func (m *MeshConfig) GetNetwork() string {
	if m == nil || m.Network == "" {
		return "100.0.0.0/8"
	}
	return m.Network
}

// GetDomainSuffixes returns the domain suffixes this node can resolve.
func (m *MeshConfig) GetDomainSuffixes() []string {
	if m == nil {
		return nil
	}
	return m.DomainSuffixes
}

// GetStaticDomainSuffixes returns the static domain suffix routes for IPIP tunneling.
func (m *MeshConfig) GetStaticDomainSuffixes() []MeshStaticDomainSuffix {
	if m == nil {
		return nil
	}
	return m.StaticDomainSuffixes
}

// EnsureEntryIDs backfills the stable admin IDs for Advertise/DomainSuffixes
// so the console can address rows by ID instead of by display position.
// Returns true when it changed anything (caller should persist).
func (m *MeshConfig) EnsureEntryIDs() bool {
	if m == nil {
		return false
	}
	changed := false
	fix := func(vals []string, ids []uint64) []uint64 {
		for len(ids) < len(vals) {
			m.NextMeshEntryID++
			ids = append(ids, m.NextMeshEntryID)
			changed = true
		}
		if len(ids) > len(vals) {
			ids = ids[:len(vals)]
			changed = true
		}
		for _, id := range ids {
			if id > m.NextMeshEntryID {
				m.NextMeshEntryID = id
			}
		}
		return ids
	}
	m.AdvertiseIDs = fix(m.Advertise, m.AdvertiseIDs)
	m.DomainSuffixIDs = fix(m.DomainSuffixes, m.DomainSuffixIDs)
	return changed
}

func indexOfMeshEntryID(ids []uint64, id uint64) int {
	for i, v := range ids {
		if v == id {
			return i
		}
	}
	return -1
}

// AdvertiseIndexByID returns the storage index for an advertise route ID.
func (m *MeshConfig) AdvertiseIndexByID(id uint64) int {
	if m == nil {
		return -1
	}
	return indexOfMeshEntryID(m.AdvertiseIDs, id)
}

// DomainSuffixIndexByID returns the storage index for a domain-suffix ID.
func (m *MeshConfig) DomainSuffixIndexByID(id uint64) int {
	if m == nil {
		return -1
	}
	return indexOfMeshEntryID(m.DomainSuffixIDs, id)
}

// meshEntryEnabled reports whether id is absent from the disabled-ID list.
func meshEntryEnabled(disabled []uint64, id uint64) bool {
	return indexOfMeshEntryID(disabled, id) < 0
}

// setMeshEntryEnabled adds/removes id in the disabled-ID list without
// disturbing the relative order of the remaining entries.
func setMeshEntryEnabled(disabled []uint64, id uint64, enabled bool) []uint64 {
	out := make([]uint64, 0, len(disabled)+1)
	for _, d := range disabled {
		if d != id {
			out = append(out, d)
		}
	}
	if !enabled {
		out = append(out, id)
	}
	return out
}

// AdvertiseEntryEnabled reports whether a prefix-route entry is enabled.
func (m *MeshConfig) AdvertiseEntryEnabled(id uint64) bool {
	if m == nil {
		return false
	}
	return meshEntryEnabled(m.DisabledAdvertiseIDs, id)
}

// DomainSuffixEntryEnabled reports whether a domain-route entry is enabled.
func (m *MeshConfig) DomainSuffixEntryEnabled(id uint64) bool {
	if m == nil {
		return false
	}
	return meshEntryEnabled(m.DisabledDomainSuffixIDs, id)
}

// SetAdvertiseEntryEnabled parks or restores a prefix-route entry.
func (m *MeshConfig) SetAdvertiseEntryEnabled(id uint64, enabled bool) {
	if m == nil {
		return
	}
	m.DisabledAdvertiseIDs = setMeshEntryEnabled(m.DisabledAdvertiseIDs, id, enabled)
}

// SetDomainSuffixEntryEnabled parks or restores a domain-route entry.
func (m *MeshConfig) SetDomainSuffixEntryEnabled(id uint64, enabled bool) {
	if m == nil {
		return
	}
	m.DisabledDomainSuffixIDs = setMeshEntryEnabled(m.DisabledDomainSuffixIDs, id, enabled)
}

// ActiveAdvertise returns the prefix routes that are currently live
// (disabled entries filtered out). This is what the mesh manager must use for
// gossip and egress selection.
func (m *MeshConfig) ActiveAdvertise() []string {
	if m == nil || m.RoutesDisabled {
		return nil
	}
	out := make([]string, 0, len(m.Advertise))
	for i, cidr := range m.Advertise {
		id := uint64(0)
		if i < len(m.AdvertiseIDs) {
			id = m.AdvertiseIDs[i]
		}
		if id != 0 && !meshEntryEnabled(m.DisabledAdvertiseIDs, id) {
			continue
		}
		out = append(out, cidr)
	}
	return out
}

// ActiveDomainSuffixes returns the domain routes that are currently live.
func (m *MeshConfig) ActiveDomainSuffixes() []string {
	if m == nil || m.RoutesDisabled {
		return nil
	}
	out := make([]string, 0, len(m.DomainSuffixes))
	for i, suffix := range m.DomainSuffixes {
		id := uint64(0)
		if i < len(m.DomainSuffixIDs) {
			id = m.DomainSuffixIDs[i]
		}
		if id != 0 && !meshEntryEnabled(m.DisabledDomainSuffixIDs, id) {
			continue
		}
		out = append(out, suffix)
	}
	return out
}

// PruneDisabledEntryIDs drops parked IDs whose entries no longer exist
// (delete, wholesale list replacement). Returns true when it changed anything.
func (m *MeshConfig) PruneDisabledEntryIDs() bool {
	if m == nil {
		return false
	}
	prune := func(disabled []uint64, ids []uint64) []uint64 {
		out := disabled[:0]
		for _, d := range disabled {
			if indexOfMeshEntryID(ids, d) >= 0 {
				out = append(out, d)
			}
		}
		return out
	}
	changed := false
	a := prune(m.DisabledAdvertiseIDs, m.AdvertiseIDs)
	if len(a) != len(m.DisabledAdvertiseIDs) {
		changed = true
	}
	m.DisabledAdvertiseIDs = a
	d := prune(m.DisabledDomainSuffixIDs, m.DomainSuffixIDs)
	if len(d) != len(m.DisabledDomainSuffixIDs) {
		changed = true
	}
	m.DisabledDomainSuffixIDs = d
	return changed
}
