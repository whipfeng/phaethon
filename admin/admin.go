package admin

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"html/template"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/bcrypt"

	"phaethon/config"
	"phaethon/connlog"
	"phaethon/db"
	"phaethon/dialer"
	"phaethon/identity"
	"phaethon/mesh"
	"phaethon/p2p"
	"phaethon/reverse"
	"phaethon/server"
	"phaethon/task"
	"phaethon/tun"
	"phaethon/util"
)

// adminVersion is used to bust browser caches for embedded static files.
// It is set once at process startup so a new deployment forces clients to
// re-fetch app.js / style.css / i18n.js.
var adminVersion = os.Getenv("PHAETHON_VERSION")

func init() {
	if adminVersion == "" {
		adminVersion = fmt.Sprintf("%d", time.Now().Unix())
	}
}

const (
	captchaFailedAttempts = 3
	captchaAttemptWindow  = 15 * time.Minute
	captchaTTL            = 10 * time.Minute
	// loginBackoffBase/Max shape the delay applied to the next login attempt
	// once the captcha threshold has been crossed: 1s, 2s, 4s ... capped.
	loginBackoffBase = time.Second
	loginBackoffMax  = 30 * time.Second
	// loginStateTTL bounds how long an idle per-source entry is retained.
	loginStateTTL       = captchaAttemptWindow + 10*time.Minute
	captchaDigits       = 4
	captchaWidth        = 140
	captchaHeight       = 54
	captchaDigitWidth   = 24
	captchaDigitHeight  = 40
	captchaDigitPadding = 8
)

// loginSecurity tracks per-client CAPTCHA and backoff state.
var (
	loginAttemptMu sync.Mutex
	loginAttempts  = make(map[string]*loginState)
	captchaStoreMu sync.Mutex
	captchaStore   = make(map[string]captchaEntry)
)

// loginState is the per-source brute-force state. strikes counts consecutive
// failures and drives the exponential backoff; it decays once the failure
// window has passed.
type loginState struct {
	attempts    []time.Time
	strikes     int
	nextAllowed time.Time
	last        time.Time
}

type captchaEntry struct {
	code    string
	expires time.Time
}

// clientIP returns the originating client address, preferring X-Forwarded-For
// when the admin panel is served behind a reverse proxy.
//
// Forwarding headers are only honoured when the immediate peer is loopback or
// a private-network address. The admin listener is frequently exposed directly
// on the public internet, and trusting these headers unconditionally would let
// an attacker rotate them per request to dodge per-source throttling.
func clientIP(r *http.Request) string {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	if !trustedProxyPeer(peer) {
		return peer
	}
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		if i := strings.Index(fwd, ","); i != -1 {
			fwd = strings.TrimSpace(fwd[:i])
		}
		if fwd != "" {
			return fwd
		}
	}
	if ri := r.Header.Get("X-Real-Ip"); ri != "" {
		return ri
	}
	return peer
}

func trustedProxyPeer(peer string) bool {
	ip := net.ParseIP(peer)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate()
}

// recordFailedLogin bumps the failure state and arms the backoff once the
// captcha threshold is crossed. It returns the failure count in the window and
// the consecutive strike count for logging.
func recordFailedLogin(ip string) (int, int) {
	loginAttemptMu.Lock()
	defer loginAttemptMu.Unlock()
	now := time.Now()
	cutoff := now.Add(-captchaAttemptWindow)
	st := loginAttempts[ip]
	if st == nil {
		st = &loginState{}
		loginAttempts[ip] = st
	}
	// A quiet period longer than the window resets the streak so a user who
	// mistyped once yesterday does not start one strike away from a penalty.
	if !st.last.IsZero() && now.Sub(st.last) > captchaAttemptWindow {
		st.strikes = 0
		st.attempts = nil
	}
	fresh := st.attempts[:0]
	for _, t := range st.attempts {
		if t.After(cutoff) {
			fresh = append(fresh, t)
		}
	}
	st.attempts = append(fresh, now)
	st.strikes++
	st.last = now
	if st.strikes >= captchaFailedAttempts {
		shift := st.strikes - captchaFailedAttempts
		if shift > 6 {
			shift = 6
		}
		delay := loginBackoffBase << uint(shift)
		if delay > loginBackoffMax {
			delay = loginBackoffMax
		}
		st.nextAllowed = now.Add(delay)
	}
	return len(st.attempts), st.strikes
}

func clearFailedLogins(ip string) {
	loginAttemptMu.Lock()
	defer loginAttemptMu.Unlock()
	delete(loginAttempts, ip)
}

// loginBlockedFor reports how long the caller must wait before its next
// attempt is accepted. The wait is enforced by rejecting with 429 rather than
// sleeping in the handler, so pending connections cannot pin goroutines.
func loginBlockedFor(ip string) time.Duration {
	loginAttemptMu.Lock()
	defer loginAttemptMu.Unlock()
	st := loginAttempts[ip]
	if st == nil {
		return 0
	}
	if d := time.Until(st.nextAllowed); d > 0 {
		return d
	}
	return 0
}

func captchaRequiredFor(ip string) bool {
	loginAttemptMu.Lock()
	defer loginAttemptMu.Unlock()
	cutoff := time.Now().Add(-captchaAttemptWindow)
	st := loginAttempts[ip]
	if st == nil {
		return false
	}
	count := 0
	for _, t := range st.attempts {
		if t.After(cutoff) {
			count++
		}
	}
	return count >= captchaFailedAttempts
}

// pruneLoginAttempts drops idle per-source entries so spoofed or diverse
// sources cannot grow the map without bound.
func pruneLoginAttempts() {
	loginAttemptMu.Lock()
	defer loginAttemptMu.Unlock()
	cutoff := time.Now().Add(-loginStateTTL)
	for ip, st := range loginAttempts {
		if st.last.Before(cutoff) && !time.Now().Before(st.nextAllowed) {
			delete(loginAttempts, ip)
		}
	}
}

func storeCaptcha(ip, code string) {
	captchaStoreMu.Lock()
	defer captchaStoreMu.Unlock()
	captchaStore[ip] = captchaEntry{code: code, expires: time.Now().Add(captchaTTL)}
}

func verifyCaptcha(ip, code string) bool {
	if code == "" {
		return false
	}
	captchaStoreMu.Lock()
	defer captchaStoreMu.Unlock()
	entry, ok := captchaStore[ip]
	if !ok || time.Now().After(entry.expires) {
		return false
	}
	delete(captchaStore, ip)
	return strings.EqualFold(entry.code, code)
}

func cleanupCaptchas() {
	captchaStoreMu.Lock()
	defer captchaStoreMu.Unlock()
	now := time.Now()
	for ip, e := range captchaStore {
		if now.After(e.expires) {
			delete(captchaStore, ip)
		}
	}
}

// randomDigits generates a zero-padded string of n decimal digits using crypto/rand.
func randomDigits(n int) string {
	max := big.NewInt(1)
	for i := 0; i < n; i++ {
		max.Mul(max, big.NewInt(10))
	}
	v, err := rand.Int(rand.Reader, max)
	if err != nil {
		// Fall back to time-based pseudo-random if crypto source fails.
		v = big.NewInt(time.Now().UnixNano())
	}
	return fmt.Sprintf("%0"+strconv.Itoa(n)+"d", v.Int64())
}

// drawCaptcha renders the given digits as a 7-segment-style PNG image.
func drawCaptcha(digits string) ([]byte, error) {
	img := image.NewRGBA(image.Rect(0, 0, captchaWidth, captchaHeight))
	draw.Draw(img, img.Bounds(), &image.Uniform{color.RGBA{245, 245, 245, 255}}, image.Point{}, draw.Src)

	// Add light noise lines.
	for i := 0; i < 8; i++ {
		c := color.RGBA{uint8(180 + i*5), uint8(180 + i*7), uint8(200), 255}
		x1 := 5 + (i*17)%captchaWidth
		y1 := 5 + (i*11)%captchaHeight
		x2 := 10 + (i*23)%(captchaWidth-10)
		y2 := 10 + (i*19)%(captchaHeight-10)
		drawRect(img, x1, y1, x2, y2, c)
	}

	startX := (captchaWidth - (captchaDigits*captchaDigitWidth + (captchaDigits-1)*captchaDigitPadding)) / 2
	startY := (captchaHeight - captchaDigitHeight) / 2
	segColor := color.RGBA{30, 30, 30, 255}
	for i, ch := range digits {
		d := ch - '0'
		if d < 0 || d > 9 {
			d = 0
		}
		x := startX + i*(captchaDigitWidth+captchaDigitPadding)
		drawDigit(img, x, startY, byte(d), segColor)
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func drawRect(img *image.RGBA, x1, y1, x2, y2 int, c color.Color) {
	if x1 > x2 {
		x1, x2 = x2, x1
	}
	if y1 > y2 {
		y1, y2 = y2, y1
	}
	for y := y1; y <= y2; y++ {
		for x := x1; x <= x2; x++ {
			img.Set(x, y, c)
		}
	}
}

// 7-segment layout (bits: top, top-right, bottom-right, bottom, bottom-left, top-left, middle).
var digitSegments = []byte{
	0b0111111, // 0
	0b0000110, // 1
	0b1011011, // 2
	0b1001111, // 3
	0b1100110, // 4
	0b1101101, // 5
	0b1111101, // 6
	0b0000111, // 7
	0b1111111, // 8
	0b1101111, // 9
}

func drawDigit(img *image.RGBA, x, y int, d byte, c color.Color) {
	seg := digitSegments[d]
	dx := captchaDigitWidth
	dy := captchaDigitHeight
	thick := 3

	if seg&0b0000001 != 0 { // top
		drawRect(img, x+4, y+1, x+dx-4, y+thick, c)
	}
	if seg&0b0100000 != 0 { // top-left
		drawRect(img, x+1, y+4, x+thick, y+dy/2-2, c)
	}
	if seg&0b0000010 != 0 { // top-right
		drawRect(img, x+dx-thick-1, y+4, x+dx-2, y+dy/2-2, c)
	}
	if seg&0b1000000 != 0 { // middle
		drawRect(img, x+4, y+dy/2-1, x+dx-4, y+dy/2+thick-1, c)
	}
	if seg&0b0010000 != 0 { // bottom-left
		drawRect(img, x+1, y+dy/2+2, x+thick, y+dy-4, c)
	}
	if seg&0b0000100 != 0 { // bottom-right
		drawRect(img, x+dx-thick-1, y+dy/2+2, x+dx-2, y+dy-4, c)
	}
	if seg&0b0001000 != 0 { // bottom
		drawRect(img, x+4, y+dy-thick-1, x+dx-4, y+dy-2, c)
	}
}

// AdminServer provides a web management interface.
type AdminServer struct {
	config *config.AdminConfig
	stats  *StatsCollector
	server *http.Server
	// builtinServer serves connections handed over by the mesh in-process path
	// (ServeConn). It shares the OS server's handler chain plus a marker that
	// forces authentication for this entry point.
	builtinServer *http.Server
	ln            net.Listener
	tlsConfig     *tls.Config // cached TLS config for ServeConn
	mu            sync.RWMutex

	sseLast []byte // last published stats JSON

	// debugAPI enables the read-only database browser and debug endpoints
	// (pprof, stall dump). Disabled by default; set via --enable-debug-api.
	debugAPI atomic.Bool

	// OnTUNToggle is called when the user enables/disables TUN from the admin panel.
	// The main package should set this to start or stop the TUN engine directly.
	OnTUNToggle func(enable bool) error

	// GetTUNStatus returns the current TUN availability/runtime state.
	// The main package should set this so the admin panel can display it.
	GetTUNStatus func() map[string]interface{}

	// OnDHCPStaticBindingsUpdate is called when DHCP static bindings are updated via the API.
	OnDHCPStaticBindingsUpdate func(bindings []config.DHCPStaticBinding)

	// RefreshSubscription fetches the subscription for the named subscription and
	// updates its internal node pool. Set by the main package to avoid a
	// circular dependency on the dialer package.
	RefreshSubscription func(subName string) error

	// CheckGroupHealth runs a one-off health check for the named group.
	// Set by the main package.
	CheckGroupHealth func(groupName string) error

	// CheckGroupTest runs an immediate one-off test for every member of the
	// named group, including manual proxies, and persists the result.
	// Set by the main package.
	CheckGroupTest func(groupName string) error

	// CheckGroupProxyHealth runs a one-off health check for a single proxy/node in a group.
	// Set by the main package.
	CheckGroupProxyHealth func(groupName, proxyName string) (config.HealthInfo, error)

	// CheckSubscriptionHealth runs a one-off health check for a single node
	// inside a subscription. Set by the main package.
	CheckSubscriptionHealth func(subName, nodeName, url string) (config.HealthInfo, error)

	// CheckProxyHealth runs a one-off connectivity check for a top-level proxy.
	// Set by the main package.
	CheckProxyHealth func(proxyName string) (config.HealthInfo, error)

	// GetReverseBindings returns the current dynamic reverse client bindings
	// from the registry-side ControlManager. Set by the main package on the
	// registry instance so the admin UI can show dynamically registered clients.
	GetReverseBindings func() []server.PortBinding

	// ForceRemoveBinding removes a stale dynamic reverse binding by reverse ID
	// and sequence number. Set by the main package on the registry instance.
	ForceRemoveBinding func(reverseID string, seq int) error

	// OnMappingUpdate is called when a mapping is added/modified/deleted.
	// It receives the old mapping (nil for new) and new mapping (nil for delete).
	// The callback handles listener restart precisely - no full reload needed.
	OnMappingUpdate func(old, newMapping *config.Mapping) error

	// OnReverseConfigUpdate is called when a reverse config is added/updated/deleted.
	// It receives the old config (nil for new) and new config (nil for delete).
	// The callback handles starting/stopping reverse client goroutines.
	OnReverseConfigUpdate func(old, newConfig *config.ReverseConfig) error

	// OnMeshConfigUpdate is called when mesh foundational config is updated.
	// The callback handles mesh subsystem reinitialization (re-announce, rebuild routing).
	OnMeshConfigUpdate func() error

	// RequestRestart is called after an identity-changing mesh config save has
	// been persisted and the response flushed. The implementation is expected
	// to schedule a process exit (exit 0) so the watchdog/supervise-daemon
	// restarts the node with the new identity (design §3.3).
	RequestRestart func(reason string)

	// templates
	pages *pageTemplates

	// package upload/publish state (see package.go)
	packageUploadMu   sync.Mutex // one upload at a time
	packagePublishMu  sync.Mutex // one publish at a time (single-flight)
	packagePublishing atomic.Bool

	// sessionSecret is a per-process random fallback HMAC key for signed cookies,
	// used only when the admin token is empty. It is generated at startup so that
	// deployments without an explicit token are still protected against cookie forgery.
	sessionSecret []byte

	// Mesh package distribution
	peerLister     func() []PeerBrief                           // returns connected mesh peers
	selfNodeID     string                                       // 本机 mesh node id（network 清单 self 标签）
	meshDialFn     func(network, addr string) (net.Conn, error) // dials through mesh network
	dnsResolver    func(domain string) (net.IP, error)          // resolves domain through mesh DNS
	meshHTTPClient *http.Client                                 // HTTP client for mesh communication
	adminPort      int                                          // admin API port for mesh peers

	// GetCurrentVersion returns the current running version. Set by main package.
	GetCurrentVersion func() string
	// consoleMesh 控制台中转的 mesh 管理器（SetConsoleMesh 注入，main 接线一次）。
	consoleMesh *mesh.MeshManager
	// rosterAuthorizer 校验节点证书是否仍被 CA 签名 roster 授权（admin mTLS）。
	// SetRosterAuthorizer 注入；nil 时沿用旧的链+CN 行为（未接 mesh 的场景）。
	rosterAuthorizer func(nodeID, fingerprint string) bool
	// batchRelayCreate/batchRelayState 批量操作的任务投递与状态查询注入点
	// （仅测试注入假实现；生产为 nil → consolePost/consoleGet，见 batch.go）。
	batchRelayCreate func(target string, req task.CreateRequest) (string, error)
	batchRelayState  func(node, taskID string) (state, lastErr string, err error)
	// GetPlatform returns the compile-time platform identifier. Set by main package.
	GetPlatform func() string
	// GetArch returns the compile-time architecture identifier. Set by main package.
	GetArch func() string
	// ApplyPortRange 由 main 注入：把端口范围热应用到 dialer / ControlManager。
	// 参数为解析后的值，0 表示该侧不限制（UDP 的 0 表示用 OS 默认分配）。
	ApplyPortRange func(udpMin, udpMax, tcpMin, tcpMax int)

	// OnRestart is called when the user requests a process restart from the admin panel.
	// The main package should set this to trigger a graceful exit, allowing the watchdog
	// to restart the process. Set by the main package.
	OnRestart func()

	// StallDump triggers an on-demand data-plane stall diagnostic dump and
	// returns the dump file path. Set by the main package; nil when mesh is
	// disabled.
	StallDump func() (string, error)

	// StallProbe runs the StallMonitor L1 snapshot + L2 liveness probes and
	// returns the combined JSON. Set by the main package; nil when mesh is
	// disabled. Unlike StallDump it never writes a dump file.
	StallProbe func() ([]byte, error)
}

// PeerBrief contains brief information about a mesh peer.
type PeerBrief struct {
	NodeID string
}

// NewAdminServer creates a new admin server instance.
func NewAdminServer(ac *config.AdminConfig) *AdminServer {
	if ac == nil {
		ac = &config.AdminConfig{Enabled: false}
	}
	if ac.Addr == "" {
		ac.Addr = ":39999"
	}

	s := &AdminServer{
		config: ac,
		stats:  NewStatsCollector(),
	}

	// Load or generate a persistent session secret so sessions survive restarts.
	// If admin.token is configured, it will be used as the signing key instead.
	s.sessionSecret = s.loadOrGenerateSessionSecret()

	s.parseTemplates()
	return s
}

// SetDebugAPIEnabled enables the read-only database browser and debug
// endpoints. Disabled by default.
func (s *AdminServer) SetDebugAPIEnabled(v bool) {
	s.debugAPI.Store(v)
}

// SetPeerLister sets the function to list connected mesh peers.
func (s *AdminServer) SetPeerLister(f func() []PeerBrief) {
	s.peerLister = f
}

// SetSelfNodeID sets this node's own mesh node id (network inventory self label).
func (s *AdminServer) SetSelfNodeID(id string) {
	s.selfNodeID = id
}

// SetMeshDialFn sets the function to dial through the mesh network.
func (s *AdminServer) SetMeshDialFn(f func(network, addr string) (net.Conn, error), dnsResolver func(domain string) (net.IP, error)) {
	s.meshDialFn = f
	s.dnsResolver = dnsResolver
	// Initialize mesh HTTP client with DNS resolution support
	s.meshHTTPClient = &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, fmt.Errorf("parse addr: %w", err)
				}

				// Resolve domain name if needed
				if ip := net.ParseIP(host); ip == nil {
					// It's a domain name, resolve it
					if dnsResolver == nil {
						return nil, fmt.Errorf("DNS resolver not available for domain: %s", host)
					}
					fakeIP, err := dnsResolver(host)
					if err != nil {
						return nil, fmt.Errorf("resolve %s: %w", host, err)
					}
					addr = net.JoinHostPort(fakeIP.String(), port)
				}

				return f(network, addr)
			},
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12},
		},
		// Large pkg transfers over slow mesh transports shared with
		// concurrent pushes can take minutes; must exceed the server's
		// read/write budget so the server isn't the one that gives up first.
		Timeout: 300 * time.Second,
	}
}

// SetAdminPort sets the admin API port for mesh peer communication.
func (s *AdminServer) SetAdminPort(port int) {
	s.adminPort = port
}

// loadOrGenerateSessionSecret loads the session secret from database or generates a new one.
func (s *AdminServer) loadOrGenerateSessionSecret() []byte {
	// Try to load existing secret from database
	if data, err := db.GetSessionSecret(); err == nil && len(data) == 32 {
		util.LogModuleInfo("admin", "loaded session secret from database")
		return data
	}

	// Generate new secret
	secret := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, secret); err != nil {
		util.LogModuleError("admin", "failed to generate session secret: %v", err)
		return nil
	}

	// Save to database
	if err := db.PutSessionSecret(secret); err != nil {
		util.LogModuleWarn("admin", "failed to save session secret to database: %v", err)
	} else {
		util.LogModuleInfo("admin", "generated and saved session secret to database")
	}

	return secret
}

// Stats returns the stats collector for instrumentation.
func (s *AdminServer) Stats() *StatsCollector {
	return s.stats
}

// ListenAddr returns the address the admin server is listening on.
func (s *AdminServer) ListenAddr() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.ln != nil {
		return s.ln.Addr().String()
	}
	if s.config != nil {
		return s.config.Addr
	}
	return ""
}

// pageTemplates holds parsed templates for each page (layout + page content).
// Each entry is isolated so {{define "content"}} blocks don't conflict.
type pageTemplates struct {
	dashboard     *template.Template
	tun           *template.Template
	mesh          *template.Template
	logs          *template.Template
	connections   *template.Template
	proxies       *template.Template
	subscriptions *template.Template
	rules         *template.Template
	mappings      *template.Template
	resolvers     *template.Template
	admin         *template.Template
	reverseWizard *template.Template
	packagePage   *template.Template
	login         *template.Template
	setup         *template.Template
}

// templateFuncs returns the common template function map.
func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"formatBytes": formatBytes,
		"formatUptime": func(secs int64) string {
			d := time.Duration(secs) * time.Second
			h := int(d.Hours())
			m := int(d.Minutes()) % 60
			return fmt.Sprintf("%dh %dm", h, m)
		},
		"statusColor": func(status string) string {
			switch status {
			case "active":
				return "#3fb950"
			case "error":
				return "#f85149"
			default:
				return "#8b949e"
			}
		},
		"aliveIcon": func(alive bool) string {
			if alive {
				return "🟢"
			}
			return "🔴"
		},
		"lower": strings.ToLower,
		"upper": strings.ToUpper,
		// json returns raw JSON as template.JS so html/template does NOT wrap it
		// in quotes. This lets `const x = {{json .Data}};` produce a JS object/array.
		"json": func(v interface{}) template.JS {
			b, _ := json.Marshal(v)
			return template.JS(b)
		},
		"parseRule": func(rule string) []string {
			splitTarget := func(raw string) (string, string, string) {
				s := raw
				mapping := ""
				timeRange := ""
				for {
					atIdx := strings.LastIndex(s, "@")
					hashIdx := strings.LastIndex(s, "#")
					if atIdx < 0 && hashIdx < 0 {
						break
					}
					if atIdx > hashIdx {
						timeRange = s[atIdx+1:]
						s = s[:atIdx]
					} else {
						mapping = s[hashIdx+1:]
						s = s[:hashIdx]
					}
				}
				return s, mapping, timeRange
			}
			r := strings.TrimSpace(rule)
			r = strings.TrimPrefix(r, "//")
			parts := strings.Split(r, ",")
			if len(parts) == 1 {
				target, mapping, tr := splitTarget(parts[0])
				return []string{parts[0], "", target, mapping, tr}
			}
			if len(parts) == 2 {
				target, mapping, tr := splitTarget(parts[1])
				return []string{parts[0], "", target, mapping, tr}
			}
			keyword := parts[0]
			rawTarget := parts[len(parts)-1]
			value := strings.Join(parts[1:len(parts)-1], ",")
			target, mapping, tr := splitTarget(rawTarget)
			return []string{keyword, value, target, mapping, tr}
		},
		"sub": func(a, b int) int { return a - b },
		"add": func(a, b int) int { return a + b },
		"enabled": func(v *bool) bool {
			if v == nil {
				return true
			}
			return *v
		},
		"ruleEnabled": func(rule string) bool {
			return !strings.HasPrefix(strings.TrimSpace(rule), "//")
		},
		"p2pCompatible": config.IsP2PCompatibleType,
		"proxyFields":   proxyProtocolFields,
		"mappingFields": mappingProtocolFields,
		"host": func(addr string) string {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return addr
			}
			return host
		},
	}
}

// parseTemplates loads embedded HTML templates per-page.
func (s *AdminServer) parseTemplates() {
	funcs := templateFuncs()

	// Read layout content once
	layoutData, err := templates.ReadFile("templates/layout.html")
	if err != nil {
		panic(fmt.Sprintf("read layout.html fail: %v", err))
	}

	parsePage := func(name string) *template.Template {
		pageData, err := templates.ReadFile("templates/" + name)
		if err != nil {
			panic(fmt.Sprintf("read %s fail: %v", name, err))
		}
		// Combine: layout defines the base, page defines content block
		t := template.Must(template.New("").Funcs(funcs).Parse(string(layoutData)))
		t = template.Must(t.Parse(string(pageData)))
		return t
	}

	parseStandalone := func(name string) *template.Template {
		pageData, err := templates.ReadFile("templates/" + name)
		if err != nil {
			panic(fmt.Sprintf("read %s fail: %v", name, err))
		}
		return template.Must(template.New("").Funcs(funcs).Parse(string(pageData)))
	}

	s.pages = &pageTemplates{
		dashboard:     parsePage("dashboard.html"),
		tun:           parsePage("tun.html"),
		mesh:          parsePage("mesh.html"),
		logs:          parsePage("logs.html"),
		connections:   parsePage("connections.html"),
		proxies:       parsePage("proxies.html"),
		subscriptions: parsePage("subscriptions.html"),
		rules:         parsePage("rules.html"),
		mappings:      parsePage("mappings.html"),
		resolvers:     parsePage("resolvers.html"),
		admin:         parsePage("admin.html"),
		reverseWizard: parsePage("reverse-wizard.html"),
		packagePage:   parsePage("package.html"),
		login:         parseStandalone("login.html"),
		setup:         parseStandalone("setup.html"),
	}
}

// buildTLSConfigFromIdentity 用节点身份证书构建 admin TLS 配置：
// 服务端证书即身份证书（CN=nodeID），ClientCA 池取同一 mesh CA——
// 节点互信与运维证书同源，校验逻辑与文件 CA 分支一致。
func buildTLSConfigFromIdentity(id *identity.Identity, authEnabled bool) *tls.Config {
	cfg := &tls.Config{
		Certificates: []tls.Certificate{id.Certificate},
		MinVersion:   tls.VersionTLS12,
		ClientCAs:    id.CACertPool,
		ClientAuth:   tls.VerifyClientCertIfGiven,
	}
	if authEnabled {
		util.LogModuleInfo("admin", "TLS from identity cert CN=%s (auth enabled: mTLS or password)", id.NodeID)
	} else {
		util.LogModuleInfo("admin", "TLS from identity cert CN=%s (auth disabled for OS listener; built-in direct still requires auth)", id.NodeID)
	}
	return cfg
}

const (
	defaultAdminPort       = 39999
	adminPortFallbackTries = 9 // 39998 .. 39990
)

// listenAdminConsole binds addr, auto-backing off the default console port
// when it is already in use. An explicitly configured non-default port fails
// fast: silently moving it would mask a misconfiguration.
func listenAdminConsole(addr string, listen func(network, addr string) (net.Listener, error)) (net.Listener, string, error) {
	ln, err := listen("tcp", addr)
	if err == nil {
		return ln, addr, nil
	}
	if !isAddrInUse(err) {
		return nil, "", err
	}
	host, portStr, splitErr := net.SplitHostPort(addr)
	if splitErr != nil || portStr != strconv.Itoa(defaultAdminPort) {
		return nil, "", err
	}
	for port := defaultAdminPort - 1; port > defaultAdminPort-1-adminPortFallbackTries; port-- {
		next := net.JoinHostPort(host, strconv.Itoa(port))
		ln, lerr := listen("tcp", next)
		if lerr == nil {
			return ln, next, nil
		}
		if !isAddrInUse(lerr) {
			return nil, "", err
		}
	}
	return nil, "", err
}

// Start launches the admin HTTP server.
func (s *AdminServer) Start() error {
	util.Logger.Printf("[INFO] [admin] Start() method entered, Enabled=%v", s.config.Enabled)
	if !s.config.Enabled {
		util.LogModuleInfo("admin", "disabled, skipping")
		return nil
	}
	util.Logger.Printf("[INFO] [admin] Start() continuing after Enabled check")

	mux := http.NewServeMux()
	s.registerRoutes(mux)

	s.server = &http.Server{
		Handler: s.securityHeadersMiddleware(s.authMiddleware(mux)),
		// ReadTimeout covers the whole request including body: mesh package
		// pushes (7.9MB over slow links shared by concurrent pushes) can take
		// minutes, so keep read/write/client budgets aligned and generous.
		ReadTimeout:  300 * time.Second,
		WriteTimeout: 300 * time.Second,
		IdleTimeout:  60 * time.Second,
		// Release half-open peers early: a stalled client must not pin a read
		// slot (and the page load) for the full 300s request budget.
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Same chain for the in-process (mesh direct) path, wrapped with a marker so
	// authMiddleware cannot be bypassed even when AuthEnabled is false.
	s.builtinServer = &http.Server{
		Handler:           builtinDirectHandler{next: s.server.Handler},
		ReadTimeout:       s.server.ReadTimeout,
		WriteTimeout:      s.server.WriteTimeout,
		IdleTimeout:       s.server.IdleTimeout,
		ReadHeaderTimeout: s.server.ReadHeaderTimeout,
	}

	util.Logger.Printf("[INFO] [admin] Start() reached TLS setup check")
	// Setup TLS: AdminConfig file paths > state/tls-cert (auto-generated)
	util.Logger.Printf("[INFO] [admin] TLS setup check: TLSCert=%q, TLSKey=%q, ClientCA=%q",
		s.config.TLSCert, s.config.TLSKey, s.config.ClientCA)

	if s.config.TLSCert != "" && s.config.TLSKey != "" {
		// User-provided certificate files (file paths only, no inline PEM)
		certPEM, err := os.ReadFile(s.config.TLSCert)
		if err != nil {
			return fmt.Errorf("admin read TLS cert file fail: %w", err)
		}
		util.Logger.Printf("[INFO] [admin] TLS: loaded certificate from file: %s", s.config.TLSCert)

		keyPEM, err := os.ReadFile(s.config.TLSKey)
		if err != nil {
			return fmt.Errorf("admin read TLS key file fail: %w", err)
		}
		util.Logger.Printf("[INFO] [admin] TLS: loaded private key from file: %s", s.config.TLSKey)

		util.Logger.Printf("[INFO] [admin] TLS: parsing X509 key pair (certPEM=%d bytes, keyPEM=%d bytes)", len(certPEM), len(keyPEM))
		cert, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			util.Logger.Printf("[ERROR] [admin] TLS: X509KeyPair failed: %v", err)
			return fmt.Errorf("admin parse TLS cert/key fail: %w", err)
		}
		util.Logger.Printf("[INFO] [admin] TLS: certificate parsed successfully")
		s.tlsConfig = &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}

		// Configure mTLS CA: a user-specified ClientCA file takes priority.
		// If the file is missing/unreadable/unparsable, warn and fall back to
		// the embedded CA — a bad user path must not break startup.
		clientCAConfigured := false
		if s.config.ClientCA != "" {
			caCert, err := os.ReadFile(s.config.ClientCA)
			if err != nil {
				util.LogModuleWarn("admin", "client CA file %s unreadable (%v), falling back to embedded CA", s.config.ClientCA, err)
			} else {
				caCertPool := x509.NewCertPool()
				if !caCertPool.AppendCertsFromPEM(caCert) {
					util.LogModuleWarn("admin", "client CA file %s contains no valid PEM certificates, falling back to embedded CA", s.config.ClientCA)
				} else {
					s.tlsConfig.ClientCAs = caCertPool
					clientCAConfigured = true
					if s.config.AuthEnabled {
						s.tlsConfig.ClientAuth = tls.VerifyClientCertIfGiven
						util.LogModuleInfo("admin", "mTLS enabled with file CA (authentication enabled, mTLS or password)")
					} else {
						s.tlsConfig.ClientAuth = tls.NoClientCert
						util.LogModuleInfo("admin", "mTLS enabled with file CA (authentication disabled)")
					}
				}
			}
		}
		if !clientCAConfigured && s.config.AuthEnabled {
			util.LogModuleWarn("admin", "no ClientCA configured; client-certificate auth disabled on the OS listener (password/session still available)")
		}

		s.server.TLSConfig = s.tlsConfig
	} else if id := identity.Current(); id != nil {
		// identity/ 已部署且未显式配置证书文件：直接用身份证书服务 TLS，
		// 一套文件双用（serverAuth 服务端 + mTLS 客户端互信），见设计 §3/§4。
		s.tlsConfig = buildTLSConfigFromIdentity(id, s.config.AuthEnabled)
		s.server.TLSConfig = s.tlsConfig
	} else if s.config.MeshOnly || s.config.Enabled {
		// Fallback: load from state/tls-cert or auto-generate
		// This ensures HTTPS always works for mesh access
		cert, key, err := s.loadOrGenerateTLSCert()
		if err != nil {
			util.LogModuleWarn("admin", "failed to auto-generate TLS cert: %v, falling back to HTTP", err)
		} else {
			tlsCert, err := tls.X509KeyPair(cert, key)
			if err != nil {
				util.LogModuleWarn("admin", "failed to parse auto-generated TLS cert: %v, falling back to HTTP", err)
			} else {
				s.tlsConfig = &tls.Config{
					Certificates: []tls.Certificate{tlsCert},
					MinVersion:   tls.VersionTLS12,
				}

				s.server.TLSConfig = s.tlsConfig
				util.LogModuleInfo("admin", "auto-generated self-signed TLS certificate")
			}
		}
	}

	// Skip network listener if mesh-only mode
	if s.config.MeshOnly {
		util.LogModuleInfo("admin", "mesh-only mode enabled, no network listener")
		// Start the global version heartbeat
		util.DefaultVersionNotifier.StartHeartbeat(10 * time.Second)
		return nil
	}

	addr := s.config.Addr
	if addr == "" {
		addr = "0.0.0.0:39999"
		util.LogModuleWarn("admin", "AdminConfig.Addr is empty, using default: %s", addr)
	}
	// TLS unavailable + authentication disabled must never expose plaintext
	// admin on a non-loopback address. Fall back to local-only instead of
	// failing the whole service start (mesh/data plane keep running).
	if s.tlsConfig == nil && !s.config.AuthEnabled {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			host, port = "", "39999"
		}
		ip := net.ParseIP(host)
		if host == "" || ip == nil || !ip.IsLoopback() {
			addr = net.JoinHostPort("127.0.0.1", port)
			util.LogModuleWarn("admin", "TLS unavailable and authentication disabled; restricting admin listener to %s (configured %s)", addr, s.config.Addr)
		}
	}
	util.LogModuleInfo("admin", "starting network listener on %s", addr)
	ln, boundAddr, err := listenAdminConsole(addr, net.Listen)
	if err != nil {
		return fmt.Errorf("admin listen on %s fail: %w", addr, err)
	}
	if boundAddr != addr {
		util.LogModuleWarn("admin", "console port in use, moved admin listener from %s to %s", addr, boundAddr)
		s.mu.Lock()
		s.config.Addr = boundAddr
		cfg := *s.config
		if _, portStr, perr := net.SplitHostPort(boundAddr); perr == nil {
			if p, aerr := strconv.Atoi(portStr); aerr == nil {
				s.adminPort = p
			}
		}
		s.mu.Unlock()
		if err := db.PutAdminConfig(&cfg); err != nil {
			util.LogModuleWarn("admin", "persist admin addr %s fail: %v", boundAddr, err)
		}
		addr = boundAddr
	}
	s.ln = ln

	// Use TLS if certificate and key are configured
	if s.tlsConfig != nil {
		util.LogModuleInfo("admin", "starting on https://%s", addr)
		go func() {
			// Wrap listener with TLS and use Serve (not ServeTLS)
			tlsLn := tls.NewListener(ln, s.tlsConfig)
			if err := s.server.Serve(tlsLn); err != nil && err != http.ErrServerClosed {
				util.LogModuleError("admin", "serve error: %v", err)
			}
		}()
	} else {
		util.LogModuleInfo("admin", "starting on http://%s", addr)
		go func() {
			if err := s.server.Serve(ln); err != nil && err != http.ErrServerClosed {
				util.LogModuleError("admin", "serve error: %v", err)
			}
		}()
	}

	// Start the global version heartbeat. It is idempotent; multiple admin
	// server instances are not expected in this process.
	util.DefaultVersionNotifier.StartHeartbeat(10 * time.Second)
	return nil
}

// Close shuts down the admin server.
func (s *AdminServer) Close() error {
	// The built-in direct server has no listener of its own (connections are
	// handed over one by one); Close still terminates its active connections.
	if s.builtinServer != nil {
		_ = s.builtinServer.Close()
	}
	if s.server != nil {
		if err := s.server.Close(); err != nil {
			return err
		}
	}
	util.DefaultVersionNotifier.StopHeartbeat()
	return nil
}

// ServeConn serves a single connection using the admin server's handler.
// This allows bypassing the OS network stack for local connections (e.g., from mesh).
func (s *AdminServer) ServeConn(conn net.Conn) {
	if s.server == nil {
		util.LogModuleWarn("admin", "ServeConn called but server is nil")
		conn.Close()
		return
	}

	util.LogModuleDebug("admin", "ServeConn called from %s to %s, tlsConfig=%v", conn.RemoteAddr(), conn.LocalAddr(), s.tlsConfig != nil)

	// The listener must observe the connection's close: http.Server closes the
	// served conn when done, then loops back to Accept and would block forever
	// on doneCh. Cascade the conn's Close into ln.Close so Serve returns.
	ln := newSingleConnListener(nil)
	cascade := &closeCascadeConn{Conn: conn, onClose: func() { _ = ln.Close() }}

	// Wrap connection with TLS if configured (same as Start() does)
	var handledConn net.Conn
	if s.tlsConfig != nil {
		util.LogModuleDebug("admin", "Wrapping connection with TLS")
		handledConn = tls.Server(cascade, s.tlsConfig)
	} else {
		handledConn = cascade
	}
	ln.conn = handledConn

	// Serve blocks until the connection is closed. Use the built-in server so
	// requests carry the force-auth marker (fallback to the OS server when the
	// struct was built without Start, e.g. in unit tests).
	hs := s.builtinServer
	if hs == nil {
		hs = s.server
	}
	util.LogModuleDebug("admin", "Calling server.Serve")
	defer ln.Close()
	if err := hs.Serve(ln); err != nil && err != io.EOF {
		util.LogModuleDebug("admin", "ServeConn ended: %v", err)
	}
	util.LogModuleDebug("admin", "ServeConn finished")
}

// closeCascadeConn forwards Close to the singleConnListener so that
// http.Server's "close served conn when done" also unblocks the listener's
// Accept loop. Without it, every ServeConn call leaks its goroutine.
type closeCascadeConn struct {
	net.Conn
	onClose func()
	once    sync.Once
}

func (c *closeCascadeConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.onClose)
	return err
}

// singleConnListener is a net.Listener that yields a single connection then blocks until it's closed.
type singleConnListener struct {
	conn   net.Conn
	once   sync.Once
	doneCh chan struct{}
}

func newSingleConnListener(conn net.Conn) *singleConnListener {
	return &singleConnListener{
		conn:   conn,
		doneCh: make(chan struct{}),
	}
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	var conn net.Conn
	l.once.Do(func() {
		conn = l.conn
	})
	if conn != nil {
		return conn, nil
	}
	// Block until the connection is closed
	<-l.doneCh
	return nil, io.EOF
}

func (l *singleConnListener) Close() error {
	select {
	case <-l.doneCh:
		// Already closed
	default:
		close(l.doneCh)
	}
	return nil
}

func (l *singleConnListener) Addr() net.Addr {
	if l.conn != nil {
		return l.conn.LocalAddr()
	}
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 39999}
}

// session constants
const sessionCookieName = "admin_session"
const sessionDuration = 24 * time.Hour

// hashAdminPassword returns a bcrypt hash for a non-empty password.
func hashAdminPassword(pw string) (string, error) {
	if pw == "" {
		return "", nil
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(h), nil
}

// verifyAdminPassword reports whether pw matches a bcrypt hash. Legacy
// plaintext values are rejected on purpose: upgrades require an explicit
// password reset by the administrator.
func verifyAdminPassword(stored, pw string) bool {
	if stored == "" || pw == "" || !strings.HasPrefix(stored, "$2") {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(stored), []byte(pw)) == nil
}

// rotateSessionSecret replaces the cookie signing key and persists it, so all
// existing sessions become invalid immediately (used on password change).
func (s *AdminServer) rotateSessionSecret() error {
	secret := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, secret); err != nil {
		return err
	}
	if db.IsInitialized() {
		if err := db.PutSessionSecret(secret); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.sessionSecret = secret
	s.mu.Unlock()
	return nil
}

// signSession creates a signed session token.
func (s *AdminServer) signSession(username string, expires int64) string {
	s.mu.RLock()
	secret := string(s.sessionSecret)
	s.mu.RUnlock()
	msg := fmt.Sprintf("%s:%d", username, expires)
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(msg))
	return fmt.Sprintf("%s:%d:%s", username, expires, hex.EncodeToString(h.Sum(nil)))
}

// verifySession checks the session cookie and returns the username if valid.
func (s *AdminServer) verifySession(r *http.Request) string {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return ""
	}
	parts := strings.SplitN(c.Value, ":", 3)
	if len(parts) != 3 {
		return ""
	}
	username := parts[0]
	expires, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return ""
	}
	if time.Now().Unix() > expires {
		return ""
	}
	expected := s.signSession(username, expires)
	if !hmac.Equal([]byte(c.Value), []byte(expected)) {
		return ""
	}
	return username
}

// isPublicPath returns true for paths that don't require authentication.
func isPublicPath(path string, method string) bool {
	// Static files and auth endpoints
	// /setup and /api/setup are intentionally NOT public: they change the admin
	// credentials, so they must obey the same AuthEnabled rule as every other
	// mutating endpoint. When AuthEnabled is false the middleware lets them
	// through; when it is true the caller must already be authenticated.
	if path == "/login" || path == "/api/login" || path == "/api/captcha" ||
		strings.HasPrefix(path, "/static/") {
		return true
	}

	// Mesh package distribution endpoints (read-only: list + download).
	// The push-mode receive endpoint was retired with the pull model
	// (batch-package-operations.md §7); package intake now happens only
	// through authenticated upload/pull endpoints.
	// Published subscriptions carry their own phs_ token in the URL and must be
	// reachable by standard Clash clients, which cannot send admin headers.
	if path == "/sub" || strings.HasPrefix(path, "/sub/") {
		return true
	}

	if method == http.MethodGet {
		// GET /api/packages - list packages
		if path == "/api/packages" {
			return true
		}
		// GET /api/packages/{id}/download - download package
		if strings.HasPrefix(path, "/api/packages/") && strings.HasSuffix(path, "/download") {
			return true
		}
	}

	return false
}

// builtinDirectKey marks requests served through AdminServer.ServeConn, i.e.
// the in-process path behind <nodeid>.phn:443 / the node's own mesh VIP. That
// entry point is reachable by every mesh peer, so it must never fall back to
// the "authentication disabled" shortcut, even when the OS listener keeps the
// operator's AuthEnabled=false setting.
type builtinDirectKey struct{}

// builtinDirectHandler tags every request as arriving through ServeConn and
// then hands it to the regular admin handler chain (which contains
// authMiddleware).
type builtinDirectHandler struct{ next http.Handler }

func (h builtinDirectHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := context.WithValue(r.Context(), builtinDirectKey{}, true)
	h.next.ServeHTTP(w, r.WithContext(ctx))
}

// isBuiltinDirect reports whether the request came in through ServeConn.
func isBuiltinDirect(r *http.Request) bool {
	v, _ := r.Context().Value(builtinDirectKey{}).(bool)
	return v
}

// authMiddleware checks authentication (session or token).
func (s *AdminServer) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Public paths are always accessible
		if isPublicPath(r.URL.Path, r.Method) {
			next.ServeHTTP(w, r)
			return
		}

		// Authentication is enforced when AuthEnabled is true, and always on
		// the in-process (mesh direct) path: that path bypasses the OS listener
		// (and its firewall/loopback restrictions), so AuthEnabled=false must not
		// open the console to the whole mesh.
		authRequired := s.config.AuthEnabled || isBuiltinDirect(r)

		// If auth is not required, allow everything
		if !authRequired {
			next.ServeHTTP(w, r)
			return
		}

		// Authentication required: try multiple auth methods (user chooses)

		// 1. Try mTLS client certificate authentication
		// Valid CN values: "all" (global cert) or current mesh nodeID (node cert)
		// VerifiedChains proves the certificate chained to the configured client
		// CA; without it a listener that ever requests (rather than verifies)
		// client certs would trust an arbitrary self-signed one.
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 && len(r.TLS.VerifiedChains) > 0 {
			cn := r.TLS.PeerCertificates[0].Subject.CommonName

			// Get current mesh nodeID for node certificate validation
			var nodeID string
			if db.IsInitialized() {
				if mesh, err := db.GetMeshConfig(); err == nil && mesh != nil {
					nodeID = mesh.NodeID
				}
			}

			// Accept "all" (ops cert) or the current nodeID. A node cert must
			// also still be authorized by the CA-signed roster, so a retired or
			// revoked identity cannot keep using admin mTLS until it expires.
			// The nodeID != "" guard prevents an empty-CN certificate from
			// matching when the node has no mesh identity configured.
			switch {
			case cn == "all":
				// Ops certs are authorized by the same roster under the reserved
				// nodeID "all", so revocation is a roster update rather than a CA
				// rotation. nil authorizer keeps legacy behavior (mesh disabled).
				allowed := true
				if s.rosterAuthorizer != nil {
					fp := fmt.Sprintf("%x", sha256.Sum256(r.TLS.PeerCertificates[0].Raw))
					allowed = s.rosterAuthorizer("all", fp)
					if !allowed {
						util.LogModuleWarn("admin", "mTLS auth failed: ops cert fingerprint %s not authorized by roster", fp)
					}
				}
				if allowed {
					util.LogModuleInfo("admin", "mTLS auth success: global cert, cn=%s", cn)
					next.ServeHTTP(w, r)
					return
				}
			case nodeID != "" && cn == nodeID:
				allowed := true
				if s.rosterAuthorizer != nil {
					fp := fmt.Sprintf("%x", sha256.Sum256(r.TLS.PeerCertificates[0].Raw))
					allowed = s.rosterAuthorizer(cn, fp)
					if !allowed {
						util.LogModuleWarn("admin", "mTLS auth failed: node cert %s fingerprint %s not authorized by roster", cn, fp)
					}
				}
				if allowed {
					util.LogModuleInfo("admin", "mTLS auth success: node cert, cn=%s", cn)
					next.ServeHTTP(w, r)
					return
				}
			default:
				util.LogModuleWarn("admin", "mTLS auth failed: invalid cn=%s (expected 'all' or nodeID=%s)", cn, nodeID)
			}
		}

		// 2. Try session-based login
		if user := s.verifySession(r); user != "" {
			next.ServeHTTP(w, r)
			return
		}

		// 3. Try signature-based auth (public key verification)
		if s.config.PublicKey != "" && s.verifySignature(r) {
			next.ServeHTTP(w, r)
			return
		}

		// 4. Try API token. Header-only by design: query-string tokens leak into
		// access logs, browser history and Referer headers. Accepted forms are
		// X-Admin-Token and Authorization: Bearer <token>.
		if s.verifyAPIToken(r) {
			next.ServeHTTP(w, r)
			return
		}

		// 5. Not authenticated — redirect to login for pages, 401 for API
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
			return
		}
		// Use a relative Location header so browsers resolve it against the
		// address bar path. This keeps sub-path nginx deployments working
		// without requiring X-Forwarded-Prefix support.
		w.Header().Set("Location", "./login")
		w.WriteHeader(http.StatusFound)
	})
}

// adminTokenFromHeader extracts an API token from request headers only.
// Query-string and cookie transport were removed so tokens cannot leak through
// access logs, browser history or Referer headers.
func adminTokenFromHeader(r *http.Request) string {
	if t := strings.TrimSpace(r.Header.Get("X-Admin-Token")); t != "" {
		return t
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

// verifyAPIToken authenticates a request by API token: DB-managed keys first,
// plus the legacy single config token for backward compatibility. Both are only
// accepted through headers.
func (s *AdminServer) verifyAPIToken(r *http.Request) bool {
	token := adminTokenFromHeader(r)
	if token == "" {
		return false
	}
	if s.config.Token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(s.config.Token)) == 1 {
		return true
	}
	if !db.IsInitialized() {
		return false
	}
	key, err := db.FindAPIKeyBySecret(token)
	if err != nil || key == nil || key.Expired(time.Now()) {
		return false
	}
	// Writing last-used on every request would turn data-plane calls into a
	// bolt write each time; one update per minute is enough for auditing.
	if key.LastUsedAt == nil || time.Since(*key.LastUsedAt) > time.Minute {
		if terr := db.TouchAPIKey(key.ID, time.Now()); terr != nil {
			util.LogModuleWarn("admin", "touch api key %s failed: %v", key.Prefix, terr)
		}
	}
	return true
}

// verifySignature checks if the request has a valid signature using the configured public key.
// Signature format: X-Signature header contains base64-encoded signature of (timestamp + "\n" + method + "\n" + path + "\n" + bodyHash)
// X-Timestamp header contains Unix timestamp (used to prevent replay attacks, valid for 5 minutes)
func (s *AdminServer) verifySignature(r *http.Request) bool {
	sigHeader := r.Header.Get("X-Signature")
	tsHeader := r.Header.Get("X-Timestamp")
	if sigHeader == "" || tsHeader == "" {
		return false
	}

	// Parse and validate timestamp (prevent replay attacks, 5-minute window)
	ts, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return false
	}
	now := time.Now().Unix()
	if abs(now-ts) > 300 { // 5 minutes
		return false
	}

	// Decode signature
	sig, err := hex.DecodeString(sigHeader)
	if err != nil {
		// Try base64 if hex fails
		sig, err = decodeBase64(sigHeader)
		if err != nil {
			return false
		}
	}

	// Read body and compute hash
	var bodyBytes []byte
	if r.Body != nil {
		bodyBytes, err = io.ReadAll(r.Body)
		if err != nil {
			return false
		}
		r.Body = io.NopCloser(bytes.NewBuffer(bodyBytes)) // Restore body for handlers
	}
	bodyHash := sha256.Sum256(bodyBytes)

	// Construct signed data: timestamp + "\n" + method + "\n" + path + "\n" + bodyHash
	signedData := fmt.Sprintf("%s\n%s\n%s\n%s",
		tsHeader,
		r.Method,
		r.URL.Path,
		hex.EncodeToString(bodyHash[:]),
	)

	// Parse public key
	block, _ := pem.Decode([]byte(s.config.PublicKey))
	if block == nil {
		return false
	}

	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return false
	}

	// Verify signature based on key type
	hash := sha256.Sum256([]byte(signedData))
	switch pubKey := pub.(type) {
	case *rsa.PublicKey:
		return rsa.VerifyPKCS1v15(pubKey, crypto.SHA256, hash[:], sig) == nil
	case *ecdsa.PublicKey:
		return ecdsa.VerifyASN1(pubKey, hash[:], sig)
	default:
		return false
	}
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

func decodeBase64(s string) ([]byte, error) {
	// Try with padding
	s = strings.TrimRight(s, "=")
	s = strings.ReplaceAll(s, "-", "+")
	s = strings.ReplaceAll(s, "_", "/")
	switch len(s) % 4 {
	case 2:
		s += "=="
	case 3:
		s += "="
	}
	return base64.StdEncoding.DecodeString(s)
}

// securityHeadersMiddleware adds Content-Security-Policy and other security
// headers to every admin response. The CSP allows only same-origin scripts,
// styles, and API calls so that externally injected resources (e.g. ISP
// captive-portal scripts) cannot block or pollute the admin UI.
func (s *AdminServer) securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy",
			"default-src 'self'; "+
				"script-src 'self' 'unsafe-inline'; "+
				"style-src 'self' 'unsafe-inline'; "+
				"img-src 'self' data:; "+
				"connect-src 'self'; "+
				"font-src 'self'; "+
				"frame-ancestors 'none'; "+
				"base-uri 'self'; "+
				"form-action 'self';")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		next.ServeHTTP(w, r)
	})
}

// handleStallDump captures an on-demand data-plane diagnostic dump (POST or GET).
func (s *AdminServer) handleStallDump(w http.ResponseWriter, r *http.Request) {
	if s.StallDump == nil {
		json.NewEncoder(w).Encode(map[string]string{"error": "stall dump unavailable (mesh disabled)"})
		return
	}
	path, err := s.StallDump()
	if err != nil {
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]string{"path": path})
}

// handleStallProbe runs the L1 snapshot + L2 probes without writing a dump
// (POST or GET). Used to verify probe legs after deploy.
func (s *AdminServer) handleStallProbe(w http.ResponseWriter, r *http.Request) {
	if s.StallProbe == nil {
		json.NewEncoder(w).Encode(map[string]string{"error": "stall probe unavailable (mesh disabled)"})
		return
	}
	result, err := s.StallProbe()
	if err != nil {
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(result)
}

// registerRoutes sets up all HTTP routes.
func (s *AdminServer) registerRoutes(mux *http.ServeMux) {
	// Static files — serve from embedded static/ directory.
	// The embed paths are "static/style.css" etc., so we strip the /static prefix.
	staticFS, _ := fs.Sub(static, "static")
	mux.Handle("/static/", http.StripPrefix("/static", getStaticHandler(staticFS)))

	// Pages
	mux.HandleFunc("/", s.handleDashboard)
	mux.HandleFunc("/tun", s.handleTUNPage)
	mux.HandleFunc("/mesh", s.handleMeshPage)
	mux.HandleFunc("/proxies", s.handleProxiesPage)
	mux.HandleFunc("/subscriptions", s.handleSubscriptionsPage)
	mux.HandleFunc("/rules", s.handleRulesPage)
	mux.HandleFunc("/partials/rules-rows", s.handleRulesRowsPartial)
	mux.HandleFunc("/partials/proxy-rows", s.handleProxyRowsPartial)
	mux.HandleFunc("/partials/proxy-groups", s.handleProxyGroupsPartial)
	mux.HandleFunc("/partials/subscription-section", s.handleSubscriptionSectionPartial)
	mux.HandleFunc("/partials/subscription-summary-rows", s.handleSubscriptionSummaryRowsPartial)
	mux.HandleFunc("/mappings", s.handleMappingsPage)
	mux.HandleFunc("/publish", s.handlePublishPage)
	mux.HandleFunc("/partials/publish-section", s.handlePublishSectionPartial)
	mux.HandleFunc("/resolvers", s.handleResolversPage)
	mux.HandleFunc("/reverse", s.handleReverseWizardPage)
	mux.HandleFunc("/logs", s.handleLogsPage)
	mux.HandleFunc("/connections", s.handleConnectionsPage)
	mux.HandleFunc("/admin", s.handleAdminPage)
	mux.HandleFunc("/package", s.handlePackagePage)
	mux.HandleFunc("/login", s.handleLoginPage)
	mux.HandleFunc("/setup", s.handleSetupPage)

	// 跨节点控制台反代入口（页面资源为相对路径，前缀剥离后复用目标节点页面）。
	mux.HandleFunc(meshProxyPrefix, s.handleMeshProxy)

	// 节点身份名单注入（CA 签发白名单的部署机下发入口，设计 §8）。
	mux.HandleFunc("/api/identity/roster", s.handleIdentityRoster)
	mux.HandleFunc("/api/identity/policy", s.handleIdentityPolicy)

	// Debug endpoints: pprof profiles and on-demand stall dump. These sit on the
	// same mux, so the existing auth middleware applies. They are additionally
	// gated by the debug API switch (disabled by default).
	debug := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !s.debugAPI.Load() {
				http.NotFound(w, r)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/debug/pprof/", debug(pprof.Index))
	mux.HandleFunc("/debug/pprof/cmdline", debug(pprof.Cmdline))
	mux.HandleFunc("/debug/pprof/profile", debug(pprof.Profile))
	mux.HandleFunc("/debug/pprof/symbol", debug(pprof.Symbol))
	mux.HandleFunc("/debug/pprof/trace", debug(pprof.Trace))
	mux.HandleFunc("/debug/dump", debug(s.handleStallDump))
	mux.HandleFunc("/debug/stall-probe", debug(s.handleStallProbe))

	// API endpoints — use HandleFunc with path checks for RESTful routing
	mux.HandleFunc("/api/stats", s.apiStats)
	mux.HandleFunc("/api/config/mesh", s.apiConfigMesh)
	mux.HandleFunc("/api/config/admin", s.apiConfigAdmin)
	mux.HandleFunc("/api/config/target", s.apiTarget)
	mux.HandleFunc("/api/config/port-range", s.apiPortRange)
	mux.HandleFunc("/api/proxies", s.apiProxies)
	mux.HandleFunc("/api/proxies/health-check/", s.apiProxyHealthCheck)
	mux.HandleFunc("/api/proxies/", s.apiProxies)
	mux.HandleFunc("/api/rules", s.apiRules)
	mux.HandleFunc("/api/rules/test", s.apiTestRule)
	mux.HandleFunc("/api/rules/", s.apiRules)
	mux.HandleFunc("/api/mappings", s.apiMappings)
	mux.HandleFunc("/api/mappings/", s.apiMappings)
	mux.HandleFunc("/api/resolvers", s.apiResolvers)
	mux.HandleFunc("/api/resolvers/", s.apiResolvers)
	mux.HandleFunc("/api/subscriptions", s.apiSubscriptions)
	mux.HandleFunc("/api/subscriptions/", s.apiSubscriptionActions)
	mux.HandleFunc("/api/groups", s.apiGroups)
	mux.HandleFunc("/api/groups/", s.apiGroupActions)
	mux.HandleFunc("/api/health", s.apiHealth)
	mux.HandleFunc("/api/connections", s.apiConnections)
	mux.HandleFunc("/api/activeconns", s.apiActiveConns)
	mux.HandleFunc("/api/reverse", s.apiReverse)
	mux.HandleFunc("/api/reverse/bindings", s.apiReverseBindings)
	mux.HandleFunc("/api/reverse/bindings/", s.apiReverseBindings)
	mux.HandleFunc("/api/reverse/", s.apiReverseItem)
	mux.HandleFunc("/api/p2p", s.apiP2P)
	mux.HandleFunc("/api/p2p/pacing", s.apiP2PPacing)
	mux.HandleFunc("/api/p2p/fairq", s.apiP2PFairQ)
	mux.HandleFunc("/api/packages", s.apiPackages)
	mux.HandleFunc("/api/packages/upload", s.apiPackageUpload)
	mux.HandleFunc("/api/packages/pull", s.apiPackagePull)
	mux.HandleFunc("/api/packages/validate-activate", s.apiPackageValidateActivate)
	mux.HandleFunc("/api/packages/network", s.apiPackagesNetwork)
	mux.HandleFunc("/api/batch/pull", s.apiBatchPull)
	mux.HandleFunc("/api/batch/activate", s.apiBatchActivate)
	mux.HandleFunc("/api/batch/", s.apiBatchItem)
	mux.HandleFunc("/api/tasks", s.apiTasks)
	mux.HandleFunc("/api/tasks/batch", func(w http.ResponseWriter, r *http.Request) {
		if sched := task.Default(); sched == nil {
			httpError(w, "task scheduler not started", http.StatusServiceUnavailable)
			return
		}
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.apiTasksBatch(w, r, task.Default())
	})
	mux.HandleFunc("/api/tasks/network", s.apiTasksNetwork)
	mux.HandleFunc("/api/tasks/", s.apiTaskItem)
	mux.HandleFunc("/api/peer-tokens", s.apiPeerTokens)
	mux.HandleFunc("/api/peer-tokens/", s.apiPeerTokenItem)
	mux.HandleFunc("/api/packages/pin", s.apiPackagePin)
	mux.HandleFunc("/api/packages/", s.apiPackageItem)
	mux.HandleFunc("/api/mesh", s.apiMesh)
	mux.HandleFunc("/api/mesh/config", s.apiMesh)
	mux.HandleFunc("/api/mesh/gossip", s.apiMesh)
	mux.HandleFunc("/api/mesh/topology", s.apiMesh)
	mux.HandleFunc("/api/mesh/domain-suffixes", s.apiMeshDomainSuffixes)
	mux.HandleFunc("/api/mesh/domain-suffixes/", s.apiMeshDomainSuffixItem)
	mux.HandleFunc("/api/mesh/advertise", s.apiMeshAdvertise)
	mux.HandleFunc("/api/mesh/advertise/", s.apiMeshAdvertiseItem)
	mux.HandleFunc("/api/mesh/route-switch", s.apiMeshRouteSwitch)
	mux.HandleFunc("/api/mesh/static-routes", s.apiMeshStaticRoutes)
	mux.HandleFunc("/api/mesh/static-routes/", s.apiMeshStaticRouteItem)
	mux.HandleFunc("/api/mesh/static-domain-suffixes", s.apiMeshStaticDomainSuffixes)
	mux.HandleFunc("/api/mesh/static-domain-suffixes/", s.apiMeshStaticDomainSuffixItem)
	mux.HandleFunc("/api/tun", s.apiTUN)
	mux.HandleFunc("/api/events", s.apiEvents)
	mux.HandleFunc("/api/versions", s.apiVersions)
	mux.HandleFunc("/api/login", s.apiLogin)
	mux.HandleFunc("/api/captcha", s.apiCaptcha)
	mux.HandleFunc("/api/logout", s.apiLogout)
	mux.HandleFunc("/api/me", s.apiMe)
	mux.HandleFunc("/api/admin/auth", s.apiAdminAuth)
	mux.HandleFunc("/api/setup", s.apiSetup)
	mux.HandleFunc("/api/restart", s.apiRestart)
	mux.HandleFunc("/api/log/modules", s.apiLogModules)
	mux.HandleFunc("/api/log-levels", s.apiLogLevels)
	mux.HandleFunc("/api/diagnostics", s.apiDiagnostics)
	mux.HandleFunc("/api/diagnostics/network", s.apiDiagnosticsNetwork)
	mux.HandleFunc("/api/ssh", s.apiSSH)
	mux.HandleFunc("/api/ssh/config", s.apiSSHConfig)
	mux.HandleFunc("/api/ssh/keys", s.apiSSHKeys)
	mux.HandleFunc("/api/ssh/keys/", s.apiSSHKeyItem)
	mux.HandleFunc("/api/api-keys", s.apiAPIKeys)
	mux.HandleFunc("/api/api-keys/", s.apiAPIKeyItem)
	mux.HandleFunc("/api/publish-tokens", s.apiPublishTokens)
	mux.HandleFunc("/api/publish-tokens/", s.apiPublishTokenItem)
	mux.HandleFunc("/api/publish-sources", s.apiPublishSources)
	mux.HandleFunc("/api/onboarding/bundles", s.apiOnboardingBundles)
	mux.HandleFunc("/api/onboarding-tokens", s.apiOnboardingTokens)
	mux.HandleFunc("/api/onboarding-tokens/", s.apiOnboardingTokenItem)
	mux.HandleFunc("/sub", s.handlePublishSub)
	mux.HandleFunc("/sub/", s.handlePublishSub)
	mux.HandleFunc("/api/db/", s.apiDatabase)
}

// ========== Page Handlers ==========

func (s *AdminServer) handleDashboard(w http.ResponseWriter, r *http.Request) {
	// Counts from the database
	proxies, _ := db.ListProxies()
	rules, _ := db.ListRules()
	mappings, _ := db.ListMappings()
	groups, _ := db.ListProxyGroups()
	subs, _ := db.ListSubscriptions()

	// Get version from GetCurrentVersion if available, otherwise fallback to env
	version := ""
	if s.GetCurrentVersion != nil {
		version = s.GetCurrentVersion()
	}
	if version == "" {
		version = os.Getenv("PHAETHON_VERSION")
	}

	data := map[string]interface{}{
		"Title":             "Dashboard",
		"Version":           version,
		"Stats":             s.stats.GetSnapshot(),
		"UptimeSeconds":     int64(time.Since(s.stats.StartTime()).Seconds()),
		"ProxyCount":        len(proxies),
		"RuleCount":         len(rules),
		"MappingCount":      len(mappings),
		"GroupCount":        len(groups),
		"SubscriptionCount": len(subs),
		"EnvInfo":           s.envInfo(),
		"SaveTarget":        "base",
		"CanSwitch":         false,
		"TUNAvailable":      tun.Available(),
		"MeshEnabled":       mesh.GlobalMeshManager != nil,
	}
	s.render(w, r, "dashboard.html", data)
}

func (s *AdminServer) handleTUNPage(w http.ResponseWriter, r *http.Request) {
	data := map[string]interface{}{
		"Title":        "TUN",
		"Version":      os.Getenv("PHAETHON_VERSION"),
		"TUNAvailable": tun.Available(),
	}
	s.render(w, r, "tun.html", data)
}

func (s *AdminServer) handleMeshPage(w http.ResponseWriter, r *http.Request) {
	data := map[string]interface{}{
		"Title":       "Mesh",
		"Version":     os.Getenv("PHAETHON_VERSION"),
		"MeshEnabled": mesh.GlobalMeshManager != nil,
	}
	s.render(w, r, "mesh.html", data)
}

func (s *AdminServer) handlePackagePage(w http.ResponseWriter, r *http.Request) {
	data := map[string]interface{}{
		"Title":   "Package",
		"Version": os.Getenv("PHAETHON_VERSION"),
	}
	s.render(w, r, "package.html", data)
}

// envInfo detects whether an environment-specific config override file exists.
func (s *AdminServer) envInfo() map[string]interface{} {
	env := os.Getenv("ENV_NAME")
	if env == "" {
		env = util.JavaProp("env.name")
	}
	info := map[string]interface{}{
		"Name":       env,
		"HasOverlay": false,
	}
	return info
}

func (s *AdminServer) proxiesPageData() map[string]interface{} {
	proxies, _ := db.ListProxies()
	groups, _ := db.ListProxyGroups()
	subs, _ := db.ListSubscriptions()

	// Ensure non-nil slices for JavaScript (nil serializes to null, not [])
	if proxies == nil {
		proxies = []*config.Proxy{}
	}
	if groups == nil {
		groups = []*config.ProxyGroup{}
	}

	// Prefer runtime groups from RuleMatcher: they have resolver callbacks
	// attached, so GetMembers() returns the full list (manual + subscription).
	// Without this swap, subscription-backed groups (e.g. Starlink-0) render
	// total=0 on the server-rendered page.
	if matcher, merr := db.GetMatcher(); merr == nil && matcher != nil {
		for i, g := range groups {
			if rg := matcher.GetGroup(g.Name); rg != nil {
				groups[i] = rg
			}
		}
	}

	// Build group stats from database (single source of truth)
	groupStats := make(map[string]map[string]interface{})
	for _, g := range groups {
		active := g.PickActiveMember()
		activeName := ""
		if active.Name != "" {
			activeName = active.Name
		}
		groupStats[g.Name] = map[string]interface{}{
			"total":  len(g.GetMembers()),
			"active": activeName,
		}
	}
	displayGroups := groups

	// Build subscription snapshot from database
	subData := make(map[string]map[string]interface{})
	for _, sub := range subs {
		subProxies := s.getSubscriptionProxies(sub.Name)
		nodes := make([]map[string]interface{}, 0, len(subProxies))
		for name, p := range subProxies {
			nodes = append(nodes, map[string]interface{}{
				"name":   name,
				"type":   p.Type,
				"server": p.Server,
				"port":   p.Port,
			})
		}
		subData[sub.Name] = map[string]interface{}{
			"nodes": nodes,
			"url":   sub.URL,
		}
	}

	// Build proxy summaries for JavaScript (includes IsP2P/IsUDP computed values)
	proxySummaries := make([]map[string]interface{}, len(proxies))
	for i, p := range proxies {
		proxySummaries[i] = proxySummary(p)
	}

	data := map[string]interface{}{
		"Title":          "Proxies",
		"Proxies":        proxies,
		"ProxySummaries": proxySummaries,
		"Groups":         displayGroups,
		"GroupStats":     groupStats,
		"Subscriptions":  subs,
		"SubData":        subData,
		"SaveTarget":     "base",
		"CanSwitch":      false,
	}

	return data
}

func (s *AdminServer) handleProxiesPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "proxies.html", s.proxiesPageData())
}

func (s *AdminServer) handleProxyRowsPartial(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.pages.proxies.ExecuteTemplate(w, "proxy-rows-response", s.proxiesPageData()); err != nil {
		http.Error(w, "render proxy rows fail: "+err.Error(), http.StatusInternalServerError)
	}
}

func (s *AdminServer) handleProxyGroupsPartial(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.pages.proxies.ExecuteTemplate(w, "proxy-groups-response", s.proxiesPageData()); err != nil {
		http.Error(w, "render proxy groups fail: "+err.Error(), http.StatusInternalServerError)
	}
}

func (s *AdminServer) subscriptionsPageData() map[string]interface{} {
	subs, _ := db.ListSubscriptions()

	// Build subscription snapshot from database
	subData := make(map[string]map[string]interface{})
	for _, sub := range subs {
		proxies := s.getSubscriptionProxies(sub.Name)
		nodes := make([]map[string]interface{}, 0, len(proxies))
		for name, p := range proxies {
			nodes = append(nodes, map[string]interface{}{
				"name":   name,
				"type":   p.Type,
				"server": p.Server,
				"port":   p.Port,
			})
		}
		subData[sub.Name] = map[string]interface{}{
			"nodes": nodes,
			"url":   sub.URL,
		}
	}

	return map[string]interface{}{
		"Title":         "Subscriptions",
		"Subscriptions": subs,
		"SubData":       subData,
		"Rows":          publishRows(),
		"SaveTarget":    "base",
		"CanSwitch":     false,
	}
}

func (s *AdminServer) handleSubscriptionsPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, "subscriptions.html", s.subscriptionsPageData())
}

func (s *AdminServer) handleSubscriptionSectionPartial(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.pages.subscriptions.ExecuteTemplate(w, "subscription-section-response", s.subscriptionsPageData()); err != nil {
		http.Error(w, "render subscriptions fail: "+err.Error(), http.StatusInternalServerError)
	}
}

func (s *AdminServer) handleSubscriptionSummaryRowsPartial(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.pages.proxies.ExecuteTemplate(w, "subscription-summary-response", s.subscriptionsPageData()); err != nil {
		http.Error(w, "render subscription summary fail: "+err.Error(), http.StatusInternalServerError)
	}
}

type publishRowView struct {
	Name       string
	Enabled    bool
	Expired    bool
	ExpiresAt  string
	EntryCount int
	Prefix     string
	Holder     string
	LastUsed   string
	CreatedAt  string
}

func formatPublishTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04")
}

func publishRows() []publishRowView {
	tokens, _ := db.ListPublishTokens()
	now := time.Now()
	rows := make([]publishRowView, 0, len(tokens))
	for _, t := range tokens {
		if t == nil {
			continue
		}
		row := publishRowView{
			Name:       t.Name,
			Enabled:    t.Enabled,
			Expired:    t.Expired(now),
			EntryCount: len(t.Entries),
			Prefix:     t.Prefix,
			Holder:     t.Holder,
			CreatedAt:  formatPublishTime(t.CreatedAt),
		}
		if t.ExpiresAt != nil {
			row.ExpiresAt = formatPublishTime(*t.ExpiresAt)
		}
		if t.LastUsedAt != nil {
			row.LastUsed = formatPublishTime(*t.LastUsedAt)
		}
		rows = append(rows, row)
	}
	return rows
}

func (s *AdminServer) publishPageData() map[string]interface{} {
	return map[string]interface{}{
		"Rows": publishRows(),
	}
}

// handlePublishPage keeps old /publish links working; the publisher now lives
// on the unified Subscriptions page.
func (s *AdminServer) handlePublishPage(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "./subscriptions", http.StatusFound)
}

func (s *AdminServer) handlePublishSectionPartial(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.pages.subscriptions.ExecuteTemplate(w, "publish-section-response", s.publishPageData()); err != nil {
		http.Error(w, "render publish section fail: "+err.Error(), http.StatusInternalServerError)
	}
}

func (s *AdminServer) handleRulesPage(w http.ResponseWriter, r *http.Request) {
	rulesWithIDs, _ := db.ListRulesWithIDs()
	proxies, _ := db.ListProxies()
	groups, _ := db.ListProxyGroups()
	mappings, _ := db.ListMappings()
	data := map[string]interface{}{
		"Title":      "Rules",
		"Rules":      rulesWithIDs,
		"Proxies":    proxies,
		"Groups":     groups,
		"Mappings":   mappings,
		"SaveTarget": "base",
		"CanSwitch":  false,
	}
	s.render(w, r, "rules.html", data)
}

// handleRulesRowsPartial renders the shared rules-row template for htmx
// refreshes. The initial page and live updates use this same template, so row
// actions cannot drift between server rendering and client-side rebuilds.
func (s *AdminServer) handleRulesRowsPartial(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rulesWithIDs, err := db.ListRulesWithIDs()
	if err != nil {
		http.Error(w, "load rules fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.pages.rules.ExecuteTemplate(w, "rules-rows-response", map[string]interface{}{
		"Rules": rulesWithIDs,
	}); err != nil {
		http.Error(w, "render rules fail: "+err.Error(), http.StatusInternalServerError)
	}
}

func (s *AdminServer) handleMappingsPage(w http.ResponseWriter, r *http.Request) {
	mappings, _ := db.ListMappings()
	data := map[string]interface{}{
		"Title":      "Mappings",
		"Mappings":   mappings,
		"SaveTarget": "base",
		"CanSwitch":  false,
	}
	s.render(w, r, "mappings.html", data)
}

func (s *AdminServer) handleResolversPage(w http.ResponseWriter, r *http.Request) {
	resolvers, _ := db.ListResolvers()
	data := map[string]interface{}{
		"Title":     "Resolvers",
		"Resolvers": resolvers,
	}
	s.render(w, r, "resolvers.html", data)
}

func (s *AdminServer) handleReverseWizardPage(w http.ResponseWriter, r *http.Request) {
	proxies, _ := db.ListProxies()
	// Load instance ReverseID (node-id from mesh config)
	instanceReverseID, _ := reverse.GetReverseID()

	// Build proxy list with reverse-support flag
	type proxyInfo struct {
		*config.Proxy
		SupportsReverse bool
	}
	var proxyInfos []proxyInfo
	for _, p := range proxies {
		supports := false
		switch p.Type {
		case "socks5", "trojan", "h_tunnel":
			supports = true
		}
		proxyInfos = append(proxyInfos, proxyInfo{p, supports})
	}

	data := map[string]interface{}{
		"Title":             "Reverse",
		"Proxies":           proxyInfos,
		"ReverseConfigs":    s.currentReverseConfigs(),
		"InstanceReverseID": instanceReverseID,
		"SaveTarget":        "base",
		"CanSwitch":         false,
	}
	s.render(w, r, "reverse-wizard.html", data)
}

func (s *AdminServer) handleLogsPage(w http.ResponseWriter, r *http.Request) {
	data := map[string]interface{}{
		"Title":   "Logs",
		"Version": os.Getenv("PHAETHON_VERSION"),
	}
	s.render(w, r, "logs.html", data)
}

func (s *AdminServer) handleConnectionsPage(w http.ResponseWriter, r *http.Request) {
	data := map[string]interface{}{
		"Title":   "Connections",
		"Version": os.Getenv("PHAETHON_VERSION"),
	}
	s.render(w, r, "connections.html", data)
}

func (s *AdminServer) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	nodeID := ""
	if mc, err := db.GetMeshConfig(); err == nil && mc != nil {
		nodeID = mc.NodeID
	}
	if err := s.pages.login.Execute(w, map[string]interface{}{
		"AuthEnabled": s.config.AuthEnabled,
		"NodeID":      nodeID,
	}); err != nil {
		util.LogModuleError("admin", "login template error: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}

func (s *AdminServer) handleSetupPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	nodeID := ""
	if mc, err := db.GetMeshConfig(); err == nil && mc != nil {
		nodeID = mc.NodeID
	}
	if err := s.pages.setup.Execute(w, map[string]interface{}{
		"AuthEnabled": s.config.AuthEnabled,
		"Username":    s.config.Username,
		"NodeID":      nodeID,
	}); err != nil {
		util.LogModuleError("admin", "setup template error: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}

func (s *AdminServer) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	data := map[string]interface{}{
		"Title": "Admin Settings",
	}
	s.render(w, r, "admin.html", data)
}

// ========== API Handlers ==========

func (s *AdminServer) apiStats(w http.ResponseWriter, r *http.Request) {
	jsonResponse(w, s.stats.GetSnapshot())
}

// NotifyGroupHealth pushes a freshly checked group health snapshot into the
// stats collector. Wired from main via db.OnGroupHealthSaved so the dashboard
// health view updates event-driven (no periodic DB scans).
func (s *AdminServer) NotifyGroupHealth(groupName string, snap map[string]config.HealthInfo) {
	s.stats.IngestGroupHealth(groupName, snap)
}

func (s *AdminServer) apiConnections(w http.ResponseWriter, r *http.Request) {
	fwdKey := r.URL.Query().Get("fwdKey")
	afterStr := r.URL.Query().Get("after")
	if afterStr != "" {
		if after, err := strconv.ParseUint(afterStr, 10, 64); err == nil {
			logs, version, stale := connlog.GetLogsSince(after)
			jsonResponse(w, map[string]interface{}{
				"version": version,
				"boot":    db.BootVersion(),
				"stale":   stale,
				"logs":    filterLogsByFwdKey(logs, fwdKey),
			})
			return
		}
	}
	logs, version, _ := connlog.GetLogsSince(0)
	jsonResponse(w, map[string]interface{}{
		"version": version,
		"boot":    db.BootVersion(),
		"stale":   true,
		"logs":    filterLogsByFwdKey(logs, fwdKey),
	})
}

// filterLogsByFwdKey keeps only events matching the cross-node correlation
// key. Empty key = no filtering (full view).
func filterLogsByFwdKey(logs []connlog.Event, fwdKey string) []connlog.Event {
	if fwdKey == "" {
		return logs
	}
	out := make([]connlog.Event, 0)
	for _, e := range logs {
		if e.FwdKey == fwdKey {
			out = append(out, e)
		}
	}
	return out
}

func (s *AdminServer) apiActiveConns(w http.ResponseWriter, r *http.Request) {
	afterStr := r.URL.Query().Get("after")
	version := connlog.GetVersion()

	if afterStr != "" {
		after, err := strconv.ParseUint(afterStr, 10, 64)
		if err == nil {
			entries, conns, stale := connlog.GetActiveConnsAfterSeq(after)
			if stale {
				jsonResponse(w, map[string]interface{}{
					"version":     version,
					"boot":        db.BootVersion(),
					"stale":       true,
					"connections": conns,
				})
				return
			}
			jsonResponse(w, map[string]interface{}{
				"version": version,
				"boot":    db.BootVersion(),
				"stale":   false,
				"journal": entries,
			})
			return
		}
	}

	conns := connlog.GetActiveConns()
	jsonResponse(w, map[string]interface{}{
		"version":     version,
		"boot":        db.BootVersion(),
		"stale":       true,
		"connections": conns,
	})
}

// apiEvents streams server-sent events for real-time status updates.
// Each connection is registered with the global VersionNotifier, which sends
// an initial heartbeat and then re-broadcasts the full version vector as a
// heartbeat whenever BumpVersion is called. A periodic heartbeat also keeps
// the connection alive and lets clients recover silently after transient
// disconnects. If SSE is unavailable, clients can fall back to /api/versions.
func (s *AdminServer) apiEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// Disable the server-level WriteTimeout for this long-lived SSE stream.
	if rc := http.NewResponseController(w); rc != nil {
		rc.SetWriteDeadline(time.Time{})
	}

	writer := util.NewSSEWriter(w)
	if writer == nil {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	util.DefaultVersionNotifier.Subscribe(writer)
	defer util.DefaultVersionNotifier.Unsubscribe(writer)

	// Wait for the client to disconnect.
	<-r.Context().Done()
}

// apiVersions returns the current full version vector for polling clients.
// It is the REST fallback used when the SSE stream is unavailable.
func (s *AdminServer) apiVersions(w http.ResponseWriter, r *http.Request) {
	jsonResponse(w, util.DefaultVersionNotifier.Versions())
}

// reverseEventPayload builds the data payload for a "reverse" SSE event from
// the current runtime reverse configuration, preferring the persisted setup
// profile for fields that are only updated there (assigned port / last error).
// reverseEventPayload builds the data payload for a "reverse" SSE event from
// the current runtime reverse configurations. It returns an array so the UI can
// display multiple reverse connections in a single process.
func (s *AdminServer) reverseEventPayload(configs []*config.ReverseConfig) interface{} {
	items := make([]map[string]interface{}, 0, len(configs))
	for _, rc := range configs {
		if rc == nil {
			continue
		}
		items = append(items, map[string]interface{}{
			"name":          rc.Name,
			"seq":           rc.Seq,
			"enabled":       rc.Enabled,
			"registryProxy": rc.RegistryProxy,
			"listenerProto": rc.ListenerProto,
			"assignedPort":  rc.AssignedPort,
			"lastError":     rc.LastError,
			"targetAddress": rc.TargetAddress,
		})
	}
	return items
}

// apiConfigMesh handles GET/PUT for mesh foundational settings.
func (s *AdminServer) apiConfigMesh(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		meshCfg, err := db.GetMeshConfig()
		if err != nil || meshCfg == nil {
			jsonResponse(w, map[string]interface{}{})
			return
		}
		jsonResponse(w, meshCfg)

	case http.MethodPut:
		var updates map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
			httpError(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		defer s.mu.Unlock()

		meshCfg, _ := db.GetMeshConfig()
		if meshCfg == nil {
			meshCfg = &config.MeshConfig{}
		}

		// Track identity fields for restart notification
		oldNodeID := meshCfg.NodeID
		oldSubnet := meshCfg.Subnet
		e2eModeUpdated := false

		// Merge updates: only update fields that are present and non-empty (kebab-case)
		if nodeID, ok := updates["node-id"].(string); ok && nodeID != "" {
			// 身份已部署：nodeID 由证书 CN 决定（设计 D3），改名走换证流程。
			if id := identity.Current(); id != nil && nodeID != id.NodeID {
				httpError(w, "identity/ 已部署：nodeID 由证书 CN（"+id.NodeID+"）决定，改名请走换证流程", http.StatusBadRequest)
				return
			}
			meshCfg.NodeID = nodeID
		}
		if mode, ok := updates["identity-mode"].(string); ok && mode != "" {
			if mode != config.IdentityModeOptional && mode != config.IdentityModeRequired {
				httpError(w, "identity-mode 仅支持 optional|required", http.StatusBadRequest)
				return
			}
			meshCfg.IdentityMode = mode
		}
		if mode, ok := updates["policy-mode"].(string); ok && mode != "" {
			if mode != config.PolicyModeOptional && mode != config.PolicyModeRequired {
				httpError(w, "policy-mode 仅支持 optional|required", http.StatusBadRequest)
				return
			}
			meshCfg.PolicyMode = mode
		}
		if mode, ok := updates["p2p-identity-mode"].(string); ok && mode != "" {
			if mode != config.IdentityModeOptional && mode != config.IdentityModeRequired {
				httpError(w, "p2p-identity-mode 仅支持 optional|required", http.StatusBadRequest)
				return
			}
			meshCfg.P2PIdentityMode = mode
		}
		if mode, ok := updates["e2e-mode"].(string); ok && mode != "" {
			mode = strings.ToLower(strings.TrimSpace(mode))
			if mode != config.E2EModeOff && mode != config.E2EModeOptional && mode != config.E2EModeRequired {
				httpError(w, "e2e-mode 仅支持 off|optional|required", http.StatusBadRequest)
				return
			}
			meshCfg.E2EMode = mode
			e2eModeUpdated = true
		}
		if subnet, ok := updates["subnet"].(string); ok && subnet != "" {
			_, sn, err := net.ParseCIDR(subnet)
			if err != nil {
				httpError(w, "subnet 不合法: "+err.Error(), http.StatusBadRequest)
				return
			}
			// 节点网段可任意规划，不要求落在 network 池内；只校验可用性。
			if err := mesh.ValidateNodeSubnet(sn); err != nil {
				httpError(w, err.Error(), http.StatusBadRequest)
				return
			}
			// 身份已部署：subnet 由签名授权策略绑定，本地改名会被邻居拒收。
			if id := identity.Current(); id != nil &&
				identity.CanonicalCIDR(meshCfg.Subnet) != identity.CanonicalCIDR(subnet) {
				httpError(w, "identity/ 已部署：subnet 由授权策略决定，修改请走 policy/换证流程", http.StatusBadRequest)
				return
			}
			meshCfg.Subnet = subnet
		}
		if network, ok := updates["network"].(string); ok && network != "" {
			meshCfg.Network = network
		}
		if domainSuffixes, ok := updates["domain-suffixes"].([]interface{}); ok {
			suffixes := make([]string, 0, len(domainSuffixes))
			for _, s := range domainSuffixes {
				if str, ok := s.(string); ok {
					suffixes = append(suffixes, str)
				}
			}
			meshCfg.DomainSuffixes = suffixes
		}
		if advertise, ok := updates["advertise"].([]interface{}); ok {
			advList := make([]string, 0, len(advertise))
			for _, a := range advertise {
				if str, ok := a.(string); ok {
					advList = append(advList, str)
				}
			}
			meshCfg.Advertise = advList
		}
		if forwardingTrace, ok := updates["forwarding-trace"].(bool); ok {
			meshCfg.ForwardingTrace = forwardingTrace
		}
		if raw, ok := updates["htunnel"]; ok {
			if raw == nil {
				meshCfg.HTunnel = nil
			} else {
				b, _ := json.Marshal(raw)
				var ht config.HTunnelConfig
				if err := json.Unmarshal(b, &ht); err != nil {
					httpError(w, "invalid htunnel: "+err.Error(), http.StatusBadRequest)
					return
				}
				meshCfg.HTunnel = &ht
			}
		}

		// Validate required fields
		if meshCfg.NodeID == "" {
			httpError(w, "node-id is required", http.StatusBadRequest)
			return
		}
		meshCfg.EnsureEntryIDs()
		// Wholesale list replacement can orphan parked IDs; keep the markers
		// in sync so a later re-added entry never inherits a stale "disabled".
		meshCfg.PruneDisabledEntryIDs()

		// Identity changes never hot-apply (design §3.3): reset the Fake-IP
		// bucket so the restarted node rebuilds its pool from scratch, then
		// persist and schedule a restart.
		identityChanged := meshCfg.NodeID != oldNodeID || meshCfg.Subnet != oldSubnet
		needRestart := identityChanged
		if identityChanged {
			if err := db.ClearFakeIPBucket(); err != nil {
				util.LogModuleWarn("admin", "failed to clear fakeip bucket before identity change: %v", err)
			} else {
				util.LogModuleInfo("admin", "fakeip bucket cleared due to identity change")
			}
		}

		if err := db.PutMeshConfig(meshCfg); err != nil {
			httpError(w, "persist mesh config fail: "+err.Error(), http.StatusInternalServerError)
			return
		}

		// Trigger mesh subsystem reinitialization (handles all changes at runtime)
		if s.OnMeshConfigUpdate != nil {
			util.LogModuleInfo("admin", "mesh config updated, triggering subsystem reinitialization")
			if err := s.OnMeshConfigUpdate(); err != nil {
				util.LogModuleWarn("admin", "mesh config update callback failed: %v", err)
			}
		} else {
			util.LogModuleWarn("admin", "mesh config updated but OnMeshConfigUpdate callback is nil")
		}

		util.LogModuleInfo("admin", "mesh config updated (node-id=%s, subnet=%s, persisted to database)",
			meshCfg.NodeID, meshCfg.GetSubnet())

		// 身份模式热生效（设计 §10）：required↔optional 切换立即作用于 LSA 门控。
		if mesh.GlobalMeshManager != nil {
			mesh.GlobalMeshManager.SetIdentityRequired(meshCfg.GetIdentityMode() == config.IdentityModeRequired)
			mesh.GlobalMeshManager.SetPolicyRequired(meshCfg.GetPolicyMode() == config.PolicyModeRequired)
		}
		config.SetP2PIdentityOptionalDefault(meshCfg.GetP2PIdentityOptionalDefault())

		// E2E 模式：required↔optional 热切；off↔on 需要重启（会话管理器和
		// netstack hook 只在启动时创建/销毁）。
		e2eRestartReason := ""
		if e2eModeUpdated && mesh.GlobalMeshManager != nil {
			newMode := meshCfg.GetE2EMode()
			running := mesh.GlobalMeshManager.E2EEnabled()
			switch {
			case newMode == config.E2EModeOff:
				if running {
					e2eRestartReason = "e2e-mode=off takes effect after restart"
				}
			case !running:
				e2eRestartReason = fmt.Sprintf("e2e-mode=%s enable takes effect after restart", newMode)
			default:
				mesh.GlobalMeshManager.SetE2ERequired(newMode == config.E2EModeRequired)
			}
		}
		if e2eRestartReason != "" {
			needRestart = true
		}

		if identityChanged {
			util.LogModuleInfo("admin", "identity changed (node-id %s->%s, subnet %s->%s), node will restart",
				oldNodeID, meshCfg.NodeID, oldSubnet, meshCfg.Subnet)
		}

		if needRestart {
			// Response first, then restart: jsonResponse writes synchronously, so
			// by the time it returns the client has the restart_required hint.
			reason := "node-id/subnet change takes effect after restart"
			restartMsg := fmt.Sprintf("identity change (node-id %s->%s, subnet %s->%s)",
				oldNodeID, meshCfg.NodeID, oldSubnet, meshCfg.Subnet)
			switch {
			case identityChanged && e2eRestartReason != "":
				reason = "identity and e2e-mode changes take effect after restart"
				restartMsg = fmt.Sprintf("identity change (node-id %s->%s, subnet %s->%s) + %s",
					oldNodeID, meshCfg.NodeID, oldSubnet, meshCfg.Subnet, e2eRestartReason)
			case e2eRestartReason != "" && !identityChanged:
				reason = e2eRestartReason
				restartMsg = e2eRestartReason
			}
			jsonResponse(w, map[string]string{
				"status":           "ok",
				"restart_required": reason,
			})
			if s.RequestRestart != nil {
				s.RequestRestart(restartMsg)
			}
		} else {
			jsonResponse(w, map[string]string{"status": "ok"})
		}

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiPortRange handles GET/PUT /api/config/port-range.
//
// GET  : {"udp":"39001-39999","tcp":"40000-41000"}（空串 = 未配置时的默认行为）
// PUT  : 同结构；校验通过后写库并通过 ApplyPortRange 热生效。
//
// 语义：UDP 空串 = 交给 OS 随机分配；TCP 空串 = 反连动态端口不受限。
func (s *AdminServer) apiPortRange(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		udp, _ := db.GetUDPPortRange()
		tcp, _ := db.GetTCPPortRange()
		jsonResponse(w, map[string]string{"udp": udp, "tcp": tcp})

	case http.MethodPut:
		var req struct {
			UDP string `json:"udp"`
			TCP string `json:"tcp"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}

		udpMin, udpMax, err := validatePortRange(req.UDP)
		if err != nil {
			util.LogModuleWarn("admin", "reject UDP port range %q: %v", req.UDP, err)
			httpError(w, "invalid udp range: "+err.Error(), http.StatusBadRequest)
			return
		}
		tcpMin, tcpMax, err := validatePortRange(req.TCP)
		if err != nil {
			util.LogModuleWarn("admin", "reject TCP port range %q: %v", req.TCP, err)
			httpError(w, "invalid tcp range: "+err.Error(), http.StatusBadRequest)
			return
		}

		udp := strings.TrimSpace(req.UDP)
		tcp := strings.TrimSpace(req.TCP)
		if err := db.PutUDPPortRange(udp); err != nil {
			util.LogModuleError("admin", "save UDP port range fail: %v", err)
			httpError(w, "save udp fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if err := db.PutTCPPortRange(tcp); err != nil {
			util.LogModuleError("admin", "save TCP port range fail: %v", err)
			httpError(w, "save tcp fail: "+err.Error(), http.StatusInternalServerError)
			return
		}

		if s.ApplyPortRange != nil {
			s.ApplyPortRange(udpMin, udpMax, tcpMin, tcpMax)
		} else {
			util.LogModuleWarn("admin", "ApplyPortRange not wired, new port range applies after restart")
		}
		util.LogModuleInfo("admin", "port range updated: udp=%q tcp=%q", udp, tcp)

		resp := map[string]interface{}{"ok": true}
		if tcp != "" {
			resp["warning"] = "TCP 端口范围变更会重建反连控制通道，现有反向连接可能短暂断开"
		}
		jsonResponse(w, resp)

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// validatePortRange 解析 "min-max"。空串返回 (0,0,nil)，表示该侧不限制。
func validatePortRange(s string) (min, max int, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, nil
	}
	parts := strings.SplitN(s, "-", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("格式应为 min-max")
	}
	min, err = strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return 0, 0, fmt.Errorf("min 不是数字")
	}
	max, err = strconv.Atoi(strings.TrimSpace(parts[1]))
	if err != nil {
		return 0, 0, fmt.Errorf("max 不是数字")
	}
	if min < 1 || max < 1 || min > 65535 || max > 65535 {
		return 0, 0, fmt.Errorf("端口须在 1-65535 之间")
	}
	if min > max {
		return 0, 0, fmt.Errorf("min 不能大于 max")
	}
	return min, max, nil
}

// apiConfigAdmin handles GET/PUT for admin foundational settings.
func (s *AdminServer) apiConfigAdmin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		// Never return credentials. The UI only needs to know whether a value
		// is configured; sensitive values are write-only.
		s.mu.RLock()
		safe := map[string]interface{}{
			"Enabled":            s.config.Enabled,
			"Addr":               s.config.Addr,
			"AuthEnabled":        s.config.AuthEnabled,
			"Username":           s.config.Username,
			"TLSCert":            s.config.TLSCert,
			"TLSKey":             s.config.TLSKey,
			"ClientCA":           s.config.ClientCA,
			"MeshOnly":           s.config.MeshOnly,
			"PackageUploadMaxMB": s.config.PackageUploadMaxMB,
			"HasPassword":        s.config.Password != "",
			"HasToken":           s.config.Token != "",
			"HasPublicKey":       s.config.PublicKey != "",
		}
		s.mu.RUnlock()
		jsonResponse(w, safe)

	case http.MethodPut:
		var updates map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
			httpError(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		rotateSecret := false
		// Register the rotation before the unlock so it runs after the lock is
		// released (defer order is LIFO).
		defer func() {
			if rotateSecret {
				if err := s.rotateSessionSecret(); err != nil {
					util.LogModuleWarn("admin", "rotate session secret failed: %v", err)
				}
			}
		}()
		defer s.mu.Unlock()

		// Merge updates: only update fields that are present (kebab-case)
		if addr, ok := updates["addr"].(string); ok && addr != "" {
			s.config.Addr = addr
		}
		if authEnabled, ok := updates["auth-enabled"].(bool); ok {
			oldAuthEnabled := s.config.AuthEnabled
			// Hot-reload: update runtime auth settings immediately
			if authEnabled != oldAuthEnabled {
				s.config.AuthEnabled = authEnabled
				util.LogModuleInfo("admin", "auth-enabled changed to %v, hot-reloaded", authEnabled)
			}
		}
		if username, ok := updates["username"].(string); ok {
			s.config.Username = username
		}
		if password, ok := updates["password"].(string); ok && password != "" {
			hashed, herr := hashAdminPassword(password)
			if herr != nil {
				httpError(w, "hash password: "+herr.Error(), http.StatusInternalServerError)
				return
			}
			s.config.Password = hashed
			rotateSecret = true
		}
		if token, ok := updates["token"].(string); ok {
			s.config.Token = token
		}
		if publicKey, ok := updates["public-key"].(string); ok {
			s.config.PublicKey = publicKey
		}
		if tlsCert, ok := updates["tls-cert"].(string); ok {
			s.config.TLSCert = tlsCert
		}
		if tlsKey, ok := updates["tls-key"].(string); ok {
			s.config.TLSKey = tlsKey
		}
		if clientCA, ok := updates["client-ca"].(string); ok {
			s.config.ClientCA = clientCA
		}
		if meshOnly, ok := updates["mesh-only"].(bool); ok {
			s.config.MeshOnly = meshOnly
		}
		if pkgMaxMB, ok := updates["PackageUploadMaxMB"].(float64); ok {
			s.config.PackageUploadMaxMB = int(pkgMaxMB)
		}

		// Validate TLS fields: only file paths allowed, no inline PEM
		if strings.HasPrefix(s.config.TLSCert, "-----BEGIN") {
			httpError(w, "TLSCert must be a file path, inline PEM not supported", http.StatusBadRequest)
			return
		}
		if strings.HasPrefix(s.config.TLSKey, "-----BEGIN") {
			httpError(w, "TLSKey must be a file path, inline PEM not supported", http.StatusBadRequest)
			return
		}
		if strings.HasPrefix(s.config.ClientCA, "-----BEGIN") {
			httpError(w, "ClientCA must be a file path, inline PEM not supported", http.StatusBadRequest)
			return
		}

		// Validate required fields
		if s.config.Addr == "" {
			httpError(w, "addr is required", http.StatusBadRequest)
			return
		}

		if err := db.PutAdminConfig(s.config); err != nil {
			httpError(w, "persist admin config fail: "+err.Error(), http.StatusInternalServerError)
			return
		}

		util.LogModuleInfo("admin", "admin config updated (addr=%s, persisted to database)", s.config.Addr)
		jsonResponse(w, map[string]string{"status": "ok"})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiProxyHealthCheck runs a one-off connectivity check for a top-level proxy.
func (s *AdminServer) apiProxyHealthCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/proxies/health-check/")
	if name == "" {
		httpError(w, "proxy name required", http.StatusBadRequest)
		return
	}
	if s.CheckProxyHealth == nil {
		httpError(w, "proxy health check not configured", http.StatusServiceUnavailable)
		return
	}
	info, err := s.CheckProxyHealth(name)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jsonResponse(w, map[string]interface{}{
		"name":            name,
		"alive":           info.Alive,
		"latencyMs":       info.Latency.Milliseconds(),
		"lastCheck":       info.LastCheck,
		"lastError":       info.LastError,
		"smoothLatencyMs": info.SmoothLatency.Milliseconds(),
		"jitterMs":        info.Jitter.Milliseconds(),
		"successRate":     info.SuccessRate,
		"checkMode":       info.CheckMode,
	})
}

func (s *AdminServer) apiRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	util.LogModuleInfo("admin", "restart requested via API")
	jsonResponse(w, map[string]string{"status": "restarting"})

	// Trigger restart after response is sent
	if s.OnRestart != nil {
		go func() {
			time.Sleep(500 * time.Millisecond)
			s.OnRestart()
		}()
	}
}

func (s *AdminServer) apiTarget(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		info := map[string]interface{}{
			"saveTarget": "base",
			"basePath":   "",
			"canSwitch":  false,
		}
		jsonResponse(w, info)

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// proxyReference describes one place where a proxy is still referenced.
type proxyReference struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// findProxyReferences returns every rule, group, proxy, or mapping that refers
// to the named proxy. It queries the database directly.
// findProxyReferences queries the database directly for cross-reference checks.
func (s *AdminServer) findProxyReferences(name string) ([]proxyReference, error) {
	var refs []proxyReference
	if name == "" {
		return refs, nil
	}

	// Query rules directly from database
	rules, err := db.ListRules()
	if err != nil {
		return nil, err
	}

	for _, rule := range rules {
		// D15: reference checks use the structured target/enabled state instead
		// of string splitting and the "//" prefix.
		target, enabled, ok := db.ParseRuleForReference(rule)
		if !ok || !enabled {
			continue
		}
		if target == name {
			refs = append(refs, proxyReference{Kind: "rule", Name: rule})
		}
	}

	// Query proxy groups directly from database
	groups, err := db.ListProxyGroups()
	if err != nil {
		return nil, err
	}

	for _, g := range groups {
		if g == nil {
			continue
		}
		for _, m := range g.ManualProxies {
			if m == name {
				refs = append(refs, proxyReference{Kind: "group", Name: g.Name})
				break
			}
		}
	}

	// Query proxies directly from database
	proxies, err := db.ListProxies()
	if err != nil {
		return nil, err
	}

	for _, p := range proxies {
		if p != nil && p.ViaProxy == name {
			refs = append(refs, proxyReference{Kind: "proxy", Name: p.Name})
		}
	}

	// Query mappings directly from database
	mappings, err := db.ListMappings()
	if err != nil {
		return nil, err
	}

	for _, m := range mappings {
		if m != nil && m.ReverseProxy == name {
			refs = append(refs, proxyReference{Kind: "mapping", Name: m.Name})
		}
	}

	// Query reverse configs directly from database
	reverseConfigs, err := db.ListReverseConfigs()
	if err != nil {
		return nil, err
	}

	for _, rc := range reverseConfigs {
		if rc != nil && rc.RegistryProxy == name {
			refs = append(refs, proxyReference{Kind: "reverse", Name: rc.Name})
		}
	}

	return refs, nil
}

// findGroupReferences returns every rule, group, proxy, mapping, or reverse
// config that refers to the named proxy group. It queries the database directly.
func (s *AdminServer) findGroupReferences(name string) ([]proxyReference, error) {
	var refs []proxyReference
	if name == "" {
		return refs, nil
	}

	// Query rules directly from database
	rules, err := db.ListRules()
	if err != nil {
		return nil, err
	}

	for _, rule := range rules {
		// D15: reference checks use the structured target/enabled state instead
		// of string splitting and the "//" prefix.
		target, enabled, ok := db.ParseRuleForReference(rule)
		if !ok || !enabled {
			continue
		}
		if target == name {
			refs = append(refs, proxyReference{Kind: "rule", Name: rule})
		}
	}

	// Query proxy groups directly from database
	groups, err := db.ListProxyGroups()
	if err != nil {
		return nil, err
	}

	for _, g := range groups {
		if g == nil || g.Name == name {
			continue
		}
		for _, m := range g.ManualProxies {
			if m == name {
				refs = append(refs, proxyReference{Kind: "group", Name: g.Name})
				break
			}
		}
	}

	// Query proxies directly from database
	proxies, err := db.ListProxies()
	if err != nil {
		return nil, err
	}

	for _, p := range proxies {
		if p != nil && p.ViaProxy == name {
			refs = append(refs, proxyReference{Kind: "proxy", Name: p.Name})
		}
	}

	// Query mappings directly from database
	mappings, err := db.ListMappings()
	if err != nil {
		return nil, err
	}

	for _, m := range mappings {
		if m != nil && m.ReverseProxy == name {
			refs = append(refs, proxyReference{Kind: "mapping", Name: m.Name})
		}
	}

	// Query reverse configs directly from database
	reverseConfigs, err := db.ListReverseConfigs()
	if err != nil {
		return nil, err
	}

	for _, rc := range reverseConfigs {
		if rc != nil && rc.RegistryProxy == name {
			refs = append(refs, proxyReference{Kind: "reverse", Name: rc.Name})
		}
	}

	return refs, nil
}

func (s *AdminServer) apiProxies(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPatch {
		// Link options (udp / p2p / p2p-udp / v2) patch only the fields sent,
		// so a console toggle never rewrites the whole proxy (which would drop
		// fields the summary does not carry, e.g. uuid or reality-opts).
		if strings.HasSuffix(r.URL.Path, "/options") {
			s.apiUpdateProxyOptions(w, r)
			return
		}
		s.apiToggleProxy(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		proxies, err := db.ListProxies()
		if err != nil {
			httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		summaries := make([]map[string]interface{}, 0, len(proxies))
		rt := p2pRuntimeByProxy()
		for _, p := range proxies {
			summaries = append(summaries, proxySummaryWithRuntime(p, rt))
		}
		jsonResponse(w, summaries)

	case http.MethodPost:
		var p config.Proxy
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			httpError(w, "decode fail", http.StatusBadRequest)
			return
		}
		if p.Name == "" || p.Type == "" {
			httpError(w, "name and type required", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		// Check if replacing an existing proxy
		existing, _ := db.GetProxy(p.Name)
		replaced := existing != nil

		// Direct database write
		if err := db.PutProxy(&p); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		if replaced {
			util.LogModuleInfo("admin", "proxy updated: %s (%s)", p.Name, p.Type)
			jsonResponse(w, proxySummary(&p))
		} else {
			util.LogModuleInfo("admin", "proxy added: %s (%s)", p.Name, p.Type)
			w.WriteHeader(http.StatusCreated)
			jsonResponse(w, proxySummary(&p))
		}

	case http.MethodDelete:
		name := strings.TrimPrefix(r.URL.Path, "/api/proxies/")
		if name == "" {
			httpError(w, "proxy name required", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		// Block deletion while the proxy is still referenced.
		refs, err := s.findProxyReferences(name)
		if err != nil {
			s.mu.Unlock()
			httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if len(refs) > 0 {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":      "proxy still referenced",
				"proxy":      name,
				"references": refs,
			})
			return
		}
		if err := db.DeleteProxy(name); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		util.LogModuleInfo("admin", "proxy deleted: %s", name)
		jsonResponse(w, map[string]string{"status": "deleted"})
	}
}

func (s *AdminServer) apiToggleProxy(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/proxies/")
	if name == "" {
		httpError(w, "proxy name required", http.StatusBadRequest)
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	// Block disabling while the proxy is still referenced.
	if !body.Enabled {
		refs, err := s.findProxyReferences(name)
		if err != nil {
			s.mu.Unlock()
			httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if len(refs) > 0 {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":      "proxy still referenced",
				"proxy":      name,
				"references": refs,
			})
			return
		}
	}
	defer s.mu.Unlock()
	p, err := db.GetProxy(name)
	if err != nil || p == nil {
		httpError(w, "proxy not found", http.StatusNotFound)
		return
	}
	p.Enabled = &body.Enabled
	if err := db.PutProxy(p); err != nil {
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	jsonResponse(w, proxySummary(p))
}

// apiUpdateProxyOptions patches individual proxy options in place. Only the
// fields present in the request body are changed; everything else is left as
// stored. This backs the proxy table's UDP switch and the P2P popover.
func (s *AdminServer) apiUpdateProxyOptions(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/proxies/")
	name = strings.TrimSuffix(name, "/options")
	if name == "" {
		httpError(w, "proxy name required", http.StatusBadRequest)
		return
	}
	var body struct {
		UDP                 *bool `json:"udp"`
		P2P                 *bool `json:"p2p"`
		P2PUDP              *bool `json:"p2p-udp"`
		P2PIdentityOptional *bool `json:"p2p-identity-optional"`
		V2                  *bool `json:"v2"`
		PathMTU             *int  `json:"path-mtu"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := db.GetProxy(name)
	if err != nil || p == nil {
		httpError(w, "proxy not found", http.StatusNotFound)
		return
	}
	if body.UDP != nil {
		p.UDP = body.UDP
	}
	if body.P2P != nil {
		p.P2P = body.P2P
	}
	if body.P2PUDP != nil {
		p.P2PUDP = body.P2PUDP
	}
	if body.P2PIdentityOptional != nil {
		p.P2PIdentityOptional = body.P2PIdentityOptional
	}
	if body.V2 != nil {
		p.V2 = *body.V2
	}
	if body.PathMTU != nil {
		if *body.PathMTU != 0 && (*body.PathMTU < 576 || *body.PathMTU > 1500) {
			httpError(w, "path-mtu must be 0 (undeclared) or within [576,1500]", http.StatusBadRequest)
			return
		}
		if *body.PathMTU == 0 {
			p.PathMTU = nil
		} else {
			v := *body.PathMTU
			p.PathMTU = &v
		}
	}
	if err := db.PutProxy(p); err != nil {
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if body.P2P != nil {
		util.LogModuleInfo("admin", "P2P %s for proxy %s", map[bool]string{true: "enabled", false: "disabled"}[*body.P2P], name)
	}
	jsonResponse(w, proxySummaryWithRuntime(p, p2pRuntimeByProxy()))
}

// validateResolver checks if a resolver contains forbidden patterns.
// Rejects resolvers that match any *.phn domains (reserved for mesh network).
func validateResolver(rv *config.Resolver) error {
	srcHost := strings.TrimSpace(rv.SrcHost)
	srcLower := strings.ToLower(srcHost)

	// Match any *.phn domain (case-insensitive)
	if strings.HasSuffix(srcLower, ".phn") {
		return fmt.Errorf("重定向禁止：*.phn 是 mesh 网络保留域名，不允许配置重定向")
	}

	return nil
}

func (s *AdminServer) apiRules(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPatch {
		s.apiToggleRule(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		// Direct database read - return rules with IDs
		rules, err := db.ListRulesWithIDs()
		if err != nil {
			httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		result := make([]map[string]interface{}, len(rules))
		for i, r := range rules {
			trimmed := strings.TrimSpace(r.Rule)
			result[i] = map[string]interface{}{
				"id":      r.ID,
				"rule":    r.Rule,
				"enabled": !strings.HasPrefix(trimmed, "//"),
			}
		}
		jsonResponse(w, result)

	case http.MethodPost:
		// Insert a rule at a specific position (or append if after_id not specified)
		var body struct {
			Rule    string `json:"rule"`
			AfterID *int64 `json:"after_id"` // nil = append to end, -1 = insert at beginning, >0 = insert after ID
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, "decode fail", http.StatusBadRequest)
			return
		}
		if body.Rule == "" {
			httpError(w, "rule required", http.StatusBadRequest)
			return
		}
		// 保存前严格校验（D15）：非法 CIDR / 未知类型 / 缺字段直接拒绝。
		if err := db.ValidateRuleString(body.Rule); err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}

		// Convert after_id: nil = append, -1 = insert at beginning (use 0 as sentinel), >0 = insert after ID
		var dbAfterID *uint64
		if body.AfterID != nil {
			if *body.AfterID == -1 {
				// Insert at beginning: use 0 as sentinel value
				zero := uint64(0)
				dbAfterID = &zero
			} else if *body.AfterID > 0 {
				v := uint64(*body.AfterID)
				dbAfterID = &v
			}
			// If after_id is 0 or other invalid value, treat as nil (append to end)
		}

		s.mu.Lock()
		newID, err := db.InsertRuleWithID(body.Rule, dbAfterID)
		s.mu.Unlock()
		if err != nil {
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		util.LogModuleInfo("admin", "rule inserted with ID %d: %s", newID, body.Rule)
		jsonResponse(w, map[string]interface{}{"status": "inserted", "id": newID})

	case http.MethodPut:
		// Update a single rule by ID: /api/rules/{id}
		pathID := strings.TrimPrefix(r.URL.Path, "/api/rules/")
		id, err := strconv.ParseUint(pathID, 10, 64)
		if err != nil {
			httpError(w, "invalid rule id", http.StatusBadRequest)
			return
		}

		var body struct {
			Rule string `json:"rule"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, "decode fail", http.StatusBadRequest)
			return
		}
		if body.Rule == "" {
			httpError(w, "rule required", http.StatusBadRequest)
			return
		}
		// 保存前严格校验（D15）。
		if err := db.ValidateRuleString(body.Rule); err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		err = db.UpdateRuleByID(id, body.Rule)
		s.mu.Unlock()
		if err != nil {
			if err == db.ErrNotFound {
				httpError(w, "rule not found", http.StatusNotFound)
				return
			}
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		util.LogModuleInfo("admin", "rule updated ID %d: %s", id, body.Rule)
		jsonResponse(w, map[string]interface{}{"status": "updated", "id": id})

	case http.MethodDelete:
		// Delete by ID: /api/rules/{id}
		pathID := strings.TrimPrefix(r.URL.Path, "/api/rules/")
		id, err := strconv.ParseUint(pathID, 10, 64)
		if err != nil {
			httpError(w, "invalid rule id", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		err = db.DeleteRuleByID(id)
		s.mu.Unlock()
		if err != nil {
			if err == db.ErrNotFound {
				httpError(w, "rule not found", http.StatusNotFound)
				return
			}
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		util.LogModuleInfo("admin", "rule deleted ID %d", id)
		jsonResponse(w, map[string]string{"status": "deleted"})
	}
}

func (s *AdminServer) apiToggleRule(w http.ResponseWriter, r *http.Request) {
	pathID := strings.TrimPrefix(r.URL.Path, "/api/rules/")
	id, err := strconv.ParseUint(pathID, 10, 64)
	if err != nil {
		httpError(w, "invalid rule id", http.StatusBadRequest)
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Read the rule by ID
	rules, err := db.ListRulesWithIDs()
	if err != nil {
		httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	var ruleStr string
	found := false
	for _, r := range rules {
		if r.ID == id {
			ruleStr = r.Rule
			found = true
			break
		}
	}
	if !found {
		httpError(w, "rule not found", http.StatusNotFound)
		return
	}
	rule := strings.TrimSpace(ruleStr)
	hasComment := strings.HasPrefix(rule, "//")
	var newRule string
	if body.Enabled && hasComment {
		newRule = strings.TrimPrefix(rule, "//")
	} else if !body.Enabled && !hasComment {
		newRule = "//" + rule
	} else {
		newRule = ruleStr // no change
	}
	if err := db.UpdateRuleByID(id, newRule); err != nil {
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	jsonResponse(w, map[string]interface{}{
		"id":      id,
		"enabled": body.Enabled,
		"rule":    newRule,
	})
}

// apiTestRule runs a destination through the real rule matcher so the rules
// page tester shows what an actual connection would resolve to, including
// mapping filters and time ranges. POST /api/rules/test
func (s *AdminServer) apiTestRule(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Target  string `json:"target"`
		Mapping string `json:"mapping"` // optional; "" = match against any mapping
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}
	target := strings.TrimSpace(body.Target)
	if target == "" {
		httpError(w, "target required", http.StatusBadRequest)
		return
	}

	host, port := target, 443
	if h, p, err := net.SplitHostPort(target); err == nil {
		if parsed, err := strconv.Atoi(p); err == nil {
			host, port = h, parsed
		} else {
			host = h
		}
	} else if ip := net.ParseIP(target); ip == nil && strings.Count(target, ":") == 1 {
		// "host:port" without brackets
		parts := strings.SplitN(target, ":", 2)
		if parsed, err := strconv.Atoi(parts[1]); err == nil && parsed > 0 && parsed <= 65535 {
			host, port = parts[0], parsed
		}
	}

	req := config.NewConnectRequest("tcp", host, port)
	resolved, proxy, matchResult, err := db.ResolveMatch(req, strings.TrimSpace(body.Mapping))
	if err != nil {
		httpError(w, "match fail: "+err.Error(), http.StatusInternalServerError)
		return
	}

	resp := map[string]interface{}{
		"matched":  matchResult != nil,
		"resolved": fmt.Sprintf("%s:%d", resolved.DstAddr, resolved.DstPort),
	}
	if matchResult != nil {
		// proxy is the rule target; actualProxy is the member a group resolved to.
		resp["proxy"] = matchResult.ProxyName
		if proxy != nil && proxy.Name != "" && proxy.Name != matchResult.ProxyName {
			resp["actualProxy"] = proxy.Name
		}
		resp["rule"] = matchResult.Rule
		resp["mapping"] = matchResult.Mapping
		resp["timeRange"] = matchResult.TimeRange
		if proxy == nil {
			resp["warning"] = fmt.Sprintf("rule target %q has no available member (group empty or proxy missing)", matchResult.ProxyName)
		}
	} else if proxy != nil && proxy.Name != "" {
		resp["proxy"] = proxy.Name
	}
	jsonResponse(w, resp)
}

func (s *AdminServer) apiMappings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPatch {
		if strings.HasSuffix(r.URL.Path, "/options") {
			s.apiUpdateMappingOptions(w, r)
			return
		}
		s.apiToggleMapping(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		mappings, err := db.ListMappings()
		if err != nil {
			httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		summaries := make([]map[string]interface{}, 0, len(mappings))
		for _, m := range mappings {
			summaries = append(summaries, mappingSummary(m))
		}
		jsonResponse(w, summaries)

	case http.MethodPost:
		var m config.Mapping
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			httpError(w, "decode fail", http.StatusBadRequest)
			return
		}
		if m.Name == "" || m.Type == "" {
			httpError(w, "name and type required", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		// Check if replacing an existing mapping
		existing, _ := db.GetMapping(m.Name)
		replaced := existing != nil
		var oldMapping *config.Mapping
		if replaced {
			oldCopy := *existing
			oldMapping = &oldCopy
		}

		if err := db.PutMapping(&m); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		// Notify runtime about mapping change
		if s.OnMappingUpdate != nil {
			if err := s.OnMappingUpdate(oldMapping, &m); err != nil {
				util.LogModuleWarn("admin", "mapping update callback failed: %v", err)
			}
		}
		db.BumpRuntimeVersion("mappings")
		if replaced {
			util.LogModuleInfo("admin", "mapping updated: %s (%s:%d)", m.Name, m.Type, m.Port)
			jsonResponse(w, mappingSummary(&m))
		} else {
			util.LogModuleInfo("admin", "mapping added: %s (%s:%d)", m.Name, m.Type, m.Port)
			w.WriteHeader(http.StatusCreated)
			jsonResponse(w, mappingSummary(&m))
		}

	case http.MethodDelete:
		name := strings.TrimPrefix(r.URL.Path, "/api/mappings/")
		if name == "" {
			httpError(w, "mapping name required", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		existing, err := db.GetMapping(name)
		if err != nil || existing == nil {
			s.mu.Unlock()
			httpError(w, "mapping not found", http.StatusNotFound)
			return
		}
		if err := db.DeleteMapping(name); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		// Notify runtime about mapping deletion
		if s.OnMappingUpdate != nil {
			if err := s.OnMappingUpdate(existing, nil); err != nil {
				util.LogModuleWarn("admin", "mapping delete callback failed: %v", err)
			}
		}
		db.BumpRuntimeVersion("mappings")
		util.LogModuleInfo("admin", "mapping deleted: %s", name)
		jsonResponse(w, map[string]string{"status": "deleted"})
	}
}

// apiUpdateMappingOptions patches security-sensitive mapping options without
// requiring the client to round-trip masked credentials.
func (s *AdminServer) apiUpdateMappingOptions(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/mappings/"), "/options")
	if name == "" {
		httpError(w, "mapping name required", http.StatusBadRequest)
		return
	}
	var body struct {
		P2PIdentityOptional *bool `json:"p2p-identity-optional"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	m, err := db.GetMapping(name)
	if err != nil || m == nil {
		s.mu.Unlock()
		httpError(w, "mapping not found", http.StatusNotFound)
		return
	}
	oldCopy := *m
	oldMapping := &oldCopy
	if body.P2PIdentityOptional != nil {
		m.P2PIdentityOptional = body.P2PIdentityOptional
	}
	if err := db.PutMapping(m); err != nil {
		s.mu.Unlock()
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.mu.Unlock()
	if s.OnMappingUpdate != nil {
		if err := s.OnMappingUpdate(oldMapping, m); err != nil {
			util.LogModuleWarn("admin", "mapping option update callback failed: %v", err)
		}
	}
	db.BumpRuntimeVersion("mappings")
	jsonResponse(w, mappingSummary(m))
}

func (s *AdminServer) apiToggleMapping(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/mappings/")
	if name == "" {
		httpError(w, "mapping name required", http.StatusBadRequest)
		return
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	m, err := db.GetMapping(name)
	if err != nil || m == nil {
		s.mu.Unlock()
		httpError(w, "mapping not found", http.StatusNotFound)
		return
	}
	oldCopy := *m
	oldMapping := &oldCopy
	m.Enabled = &body.Enabled
	if err := db.PutMapping(m); err != nil {
		s.mu.Unlock()
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.mu.Unlock()
	// 启停开关必须触发运行时回调：否则监听器不启停，改动不动态生效
	// （2026-11-30 操作员实锤：PATCH 启停后监听器原样不动）。
	if s.OnMappingUpdate != nil {
		if err := s.OnMappingUpdate(oldMapping, m); err != nil {
			util.LogModuleWarn("admin", "mapping toggle callback failed: %v", err)
		}
	}
	db.BumpRuntimeVersion("mappings")
	jsonResponse(w, mappingSummary(m))
}

func (s *AdminServer) apiResolvers(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPatch {
		name := strings.TrimPrefix(r.URL.Path, "/api/resolvers/")
		if name == "" {
			httpError(w, "resolver name required", http.StatusBadRequest)
			return
		}
		var body struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, "decode fail", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		rv, err := db.GetResolver(name)
		if err != nil || rv == nil {
			httpError(w, "resolver not found", http.StatusNotFound)
			return
		}
		rv.Enabled = &body.Enabled
		if err := db.PutResolver(rv); err != nil {
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		jsonResponse(w, resolverSummary(rv))
		return
	}
	switch r.Method {
	case http.MethodGet:
		resolvers, err := db.ListResolvers()
		if err != nil {
			httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		summaries := make([]map[string]interface{}, 0, len(resolvers))
		for _, rv := range resolvers {
			summaries = append(summaries, resolverSummary(rv))
		}
		jsonResponse(w, summaries)

	case http.MethodPost:
		var rv config.Resolver
		if err := json.NewDecoder(r.Body).Decode(&rv); err != nil {
			httpError(w, "decode fail", http.StatusBadRequest)
			return
		}
		if rv.Name == "" {
			httpError(w, "name required", http.StatusBadRequest)
			return
		}

		// Validate resolver: reject loopback domain patterns
		if err := validateResolver(&rv); err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		existing, _ := db.GetResolver(rv.Name)
		replaced := existing != nil

		if err := db.PutResolver(&rv); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		if replaced {
			util.LogModuleInfo("admin", "resolver updated: %s (%s:%d -> %s:%d)", rv.Name, rv.SrcHost, rv.SrcPort, rv.DstHost, rv.DstPort)
			jsonResponse(w, resolverSummary(&rv))
		} else {
			util.LogModuleInfo("admin", "resolver added: %s (%s:%d -> %s:%d)", rv.Name, rv.SrcHost, rv.SrcPort, rv.DstHost, rv.DstPort)
			w.WriteHeader(http.StatusCreated)
			jsonResponse(w, resolverSummary(&rv))
		}
	case http.MethodDelete:
		name := strings.TrimPrefix(r.URL.Path, "/api/resolvers/")
		if name == "" {
			httpError(w, "resolver name required", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		if err := db.DeleteResolver(name); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		util.LogModuleInfo("admin", "resolver deleted: %s", name)
		jsonResponse(w, map[string]string{"status": "deleted"})
	}
}

func resolverSummary(rv *config.Resolver) map[string]interface{} {
	if rv == nil {
		return nil
	}
	return map[string]interface{}{
		"name":        rv.Name,
		"enabled":     rv.IsEnabled(),
		"proto":       rv.Proto,
		"srcHost":     rv.SrcHost,
		"srcPort":     rv.SrcPort,
		"dstHost":     rv.DstHost,
		"dstPort":     rv.DstPort,
		"srcRelative": rv.SrcRelative,
		"srcFull":     rv.EffectiveSrcHost(),
	}
}

// apiGroupActions dispatches /api/groups/{name}/... sub-paths.
func (s *AdminServer) apiGroupActions(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/groups/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		s.apiGroups(w, r)
		return
	}
	action := parts[1]
	switch action {
	case "subscription":
		s.apiGroupSubscription(w, r)
	case "health-check":
		s.apiGroupHealthCheck(w, r)
	case "members":
		s.apiGroupMembers(w, r)
	case "test":
		s.apiGroupTest(w, r)
	case "active-member":
		s.apiGroupActiveMember(w, r)
	case "toggle":
		s.apiToggleGroup(w, r)
	default:
		s.apiGroups(w, r)
	}
}

func (s *AdminServer) apiToggleGroup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/groups/")
	parts := strings.Split(path, "/")
	if len(parts) < 1 || parts[0] == "" {
		httpError(w, "group name required", http.StatusBadRequest)
		return
	}
	name := parts[0]
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	// Block disabling while the group is still referenced.
	if !body.Enabled {
		refs, err := s.findGroupReferences(name)
		if err != nil {
			s.mu.Unlock()
			httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if len(refs) > 0 {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":      "group still referenced",
				"group":      name,
				"references": refs,
			})
			return
		}
	}
	defer s.mu.Unlock()
	g, err := db.GetProxyGroup(name)
	if err != nil || g == nil {
		httpError(w, "group not found", http.StatusNotFound)
		return
	}
	g.Enabled = &body.Enabled
	if err := db.PutProxyGroup(g); err != nil {
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	jsonResponse(w, map[string]interface{}{
		"name":    g.Name,
		"enabled": g.IsEnabled(),
		"type":    g.Type,
		"proxies": g.ManualProxies,
	})
}

// apiGroupSubscription returns/updates a group's subscription selection and filter.
func (s *AdminServer) apiGroupSubscription(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/groups/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 || parts[1] != "subscription" {
		httpError(w, "invalid subscription path", http.StatusBadRequest)
		return
	}
	groupName := parts[0]

	// Get group from database
	group, err := db.GetProxyGroup(groupName)
	if err != nil {
		httpError(w, "group not found", http.StatusNotFound)
		return
	}

	switch r.Method {
	case http.MethodGet:
		var nodes []map[string]interface{}
		var subName string
		if group.Subscription != "" {
			// Get subscription config from DB
			sub, err := db.GetSubscription(group.Subscription)
			if err == nil {
				subName = sub.Name
				// Get SubProxies from database
				proxies := s.getSubscriptionProxies(subName)
				names := make([]string, 0, len(proxies))
				for name := range proxies {
					names = append(names, name)
				}
				sort.Strings(names)
				nodes = make([]map[string]interface{}, 0, len(proxies))
				for _, name := range names {
					p := proxies[name]
					nodes = append(nodes, map[string]interface{}{
						"name":   name,
						"type":   p.Type,
						"server": p.Server,
						"port":   p.Port,
					})
				}
			}
		}
		// Health from the runtime group's in-memory snapshot (display-only,
		// no longer persisted to DB).
		runtimeGroup := group
		if matcher, err := db.GetMatcher(); err == nil && matcher != nil {
			if rg := matcher.GetGroup(groupName); rg != nil {
				runtimeGroup = rg
			}
		}
		healthMap := runtimeGroup.HealthSnapshot()
		respNodes := make([]map[string]interface{}, 0, len(nodes))
		for _, n := range nodes {
			name := n["name"].(string)
			key := "sub:" + name
			var alive bool
			var latencyMs int64
			var lastCheck time.Time
			var lastError string
			var smoothMs int64
			var jitterMs int64
			var successRate float64
			var checkMode string
			if h, ok := healthMap[key]; ok {
				alive = h.Alive
				latencyMs = h.Latency.Milliseconds()
				lastCheck = h.LastCheck
				lastError = h.LastError
				smoothMs = h.SmoothLatency.Milliseconds()
				jitterMs = h.Jitter.Milliseconds()
				successRate = h.SuccessRate
				checkMode = h.CheckMode
			}
			respNodes = append(respNodes, map[string]interface{}{
				"name":            name,
				"type":            n["type"],
				"server":          n["server"],
				"port":            n["port"],
				"alive":           alive,
				"latencyMs":       latencyMs,
				"lastCheck":       lastCheck,
				"lastError":       lastError,
				"smoothLatencyMs": smoothMs,
				"jitterMs":        jitterMs,
				"successRate":     successRate,
				"checkMode":       checkMode,
			})
		}
		jsonResponse(w, map[string]interface{}{
			"nodes":               respNodes,
			"active-member":       group.GetActiveMember(),
			"subscription":        subName,
			"type":                group.Type,
			"filter":              group.SubscriptionFilter,
			"healthCheckURL":      group.HealthCheckURL,
			"healthCheckInterval": group.HealthCheckInterval,
		})

	case http.MethodPut:
		var body struct {
			Filter       string `json:"filter"`
			ActiveMember string `json:"active-member"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			httpError(w, "decode fail", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		// Update the group in database directly
		group.SubscriptionFilter = body.Filter
		// All ActiveMember writes go through the locked setter (D16).
		if err := group.SetActiveMember(body.ActiveMember); err != nil {
			s.mu.Unlock()
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := db.PutProxyGroup(group); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		jsonResponse(w, map[string]interface{}{
			"filter":        body.Filter,
			"active-member": body.ActiveMember,
		})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiGroupHealthCheck triggers a one-off health check for a group or a single node.
func (s *AdminServer) apiGroupHealthCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/groups/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 || parts[1] != "health-check" {
		httpError(w, "invalid health-check path", http.StatusBadRequest)
		return
	}
	groupName := parts[0]
	nodeName := ""
	if len(parts) >= 3 {
		nodeName = parts[2]
	}

	if nodeName != "" {
		if s.CheckGroupProxyHealth == nil {
			httpError(w, "proxy health check not configured", http.StatusServiceUnavailable)
			return
		}
		info, err := s.CheckGroupProxyHealth(groupName, nodeName)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		jsonResponse(w, map[string]interface{}{
			"name":            nodeName,
			"alive":           info.Alive,
			"latencyMs":       info.Latency.Milliseconds(),
			"lastCheck":       info.LastCheck,
			"lastError":       info.LastError,
			"smoothLatencyMs": info.SmoothLatency.Milliseconds(),
			"jitterMs":        info.Jitter.Milliseconds(),
			"successRate":     info.SuccessRate,
			"checkMode":       info.CheckMode,
		})
		return
	}

	if s.CheckGroupHealth == nil {
		httpError(w, "health check not configured", http.StatusServiceUnavailable)
		return
	}
	if err := s.CheckGroupHealth(groupName); err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Return the runtime group's in-memory health snapshot (no DB involved).
	snap := groupHealthSnapshot(groupName)
	jsonResponse(w, snap)
}

// apiGroupMembers returns the flattened member list for a group, including
// health state and the currently active member.
func (s *AdminServer) apiGroupMembers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/groups/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 || parts[1] != "members" {
		httpError(w, "invalid members path", http.StatusBadRequest)
		return
	}
	groupName := parts[0]

	g, err := db.GetProxyGroup(groupName)
	if err != nil {
		httpError(w, "group not found", http.StatusNotFound)
		return
	}

	// 从 RuleMatcher 获取完整的组信息（包含已构建的 Members 列表）
	matcher, err := db.GetMatcher()
	if err == nil && matcher != nil {
		if runtimeGroup := matcher.GetGroup(groupName); runtimeGroup != nil {
			g = runtimeGroup
		}
	}

	jsonResponse(w, buildGroupMemberList(g))
}

// apiGroupTest runs an immediate one-off health test for every member of a
// group and returns the resulting health snapshot.
func (s *AdminServer) apiGroupTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/groups/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 || parts[1] != "test" {
		httpError(w, "invalid test path", http.StatusBadRequest)
		return
	}
	groupName := parts[0]

	if s.CheckGroupTest == nil {
		httpError(w, "group test not configured", http.StatusServiceUnavailable)
		return
	}
	if err := s.CheckGroupTest(groupName); err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Return the runtime group's in-memory health snapshot (no DB involved).
	snap := groupHealthSnapshot(groupName)
	resp := make(map[string]interface{}, len(snap))
	for key, h := range snap {
		resp[key] = map[string]interface{}{
			"alive":           h.Alive,
			"latencyMs":       h.Latency.Milliseconds(),
			"lastCheck":       h.LastCheck,
			"lastError":       h.LastError,
			"smoothLatencyMs": h.SmoothLatency.Milliseconds(),
			"jitterMs":        h.Jitter.Milliseconds(),
			"successRate":     h.SuccessRate,
			"checkMode":       h.CheckMode,
		}
	}
	jsonResponse(w, resp)
}

// groupHealthSnapshot returns the runtime group's in-memory health map, or an
// empty map if the group isn't loaded in the matcher. Health is display-only
// and deliberately not persisted.
func groupHealthSnapshot(groupName string) map[string]config.HealthInfo {
	matcher, err := db.GetMatcher()
	if err != nil || matcher == nil {
		return map[string]config.HealthInfo{}
	}
	g := matcher.GetGroup(groupName)
	if g == nil {
		return map[string]config.HealthInfo{}
	}
	return g.HealthSnapshot()
}

// apiGroupActiveMember sets the active member for a select group.
// The active member is an independent pointer into the current member list; it
// does not change group membership.
func (s *AdminServer) apiGroupActiveMember(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/groups/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 || parts[1] != "active-member" {
		httpError(w, "invalid active-member path", http.StatusBadRequest)
		return
	}
	groupName := parts[0]

	var body struct {
		Name   string `json:"name"`
		Source string `json:"source"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}
	if body.Name == "" {
		httpError(w, "name required", http.StatusBadRequest)
		return
	}
	if body.Source != "" && body.Source != "manual" && body.Source != "subscription" {
		httpError(w, "source must be manual or subscription", http.StatusBadRequest)
		return
	}

	// Get group from database
	runtimeGroup, err := db.GetProxyGroup(groupName)
	if err != nil {
		httpError(w, "group not found", http.StatusNotFound)
		return
	}
	// The DB copy is detached: without resolver callbacks it cannot enumerate
	// manual proxies or nested groups, so every membership check would fail.
	// Prefer the matcher's runtime group, which has the resolvers wired.
	if matcher, merr := db.GetMatcher(); merr == nil && matcher != nil {
		if rg := matcher.GetGroup(groupName); rg != nil {
			runtimeGroup = rg
		}
	}
	if runtimeGroup.Type != config.GroupSelect {
		httpError(w, "only select groups support active member", http.StatusBadRequest)
		return
	}

	// Validate that the requested member exists in the current membership.
	wantSub := body.Source == "subscription"
	found := false
	for _, m := range runtimeGroup.GetMembers() {
		if m.Name != body.Name {
			continue
		}
		if body.Source != "" && m.FromSubscription != wantSub {
			continue
		}
		found = true
		break
	}
	if !found {
		httpError(w, "member not found in group", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	// Update the group in database directly
	if err := runtimeGroup.SetActiveMember(body.Name); err != nil {
		util.LogModuleWarn("admin", "SetActiveMember failed: %v", err)
	}
	if err := db.PutProxyGroup(runtimeGroup); err != nil {
		s.mu.Unlock()
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.mu.Unlock()
	jsonResponse(w, map[string]interface{}{
		"name":          body.Name,
		"source":        body.Source,
		"active-member": body.Name,
	})
}

// buildGroupMemberList builds the flattened member response for a group.
func buildGroupMemberList(g *config.ProxyGroup) []map[string]interface{} {
	members := g.GetMembers()
	// Health from the runtime group's in-memory snapshot (no DB involved)
	healthMap := g.HealthSnapshot()
	active := g.PickActiveMember()

	resp := make([]map[string]interface{}, 0, len(members))
	for _, m := range members {
		source := "manual"
		if m.FromSubscription {
			source = "subscription"
		}

		key := m.HealthKey()
		var alive bool
		var latencyMs int64
		var lastCheck time.Time
		var lastError string
		var smoothMs int64
		var jitterMs int64
		var successRate float64
		var checkMode string
		if h, ok := healthMap[key]; ok {
			alive = h.Alive
			latencyMs = h.Latency.Milliseconds()
			lastCheck = h.LastCheck
			lastError = h.LastError
			smoothMs = h.SmoothLatency.Milliseconds()
			jitterMs = h.Jitter.Milliseconds()
			successRate = h.SuccessRate
			checkMode = h.CheckMode
		} else if !m.FromSubscription {
			// Manual proxies are considered alive until explicitly tested.
			alive = true
		}

		item := map[string]interface{}{
			"name":            m.Name,
			"source":          source,
			"isGroup":         m.IsGroup,
			"alive":           alive,
			"latencyMs":       latencyMs,
			"lastCheck":       lastCheck,
			"lastError":       lastError,
			"smoothLatencyMs": smoothMs,
			"jitterMs":        jitterMs,
			"successRate":     successRate,
			"checkMode":       checkMode,
			"active":          m == active,
			"selected":        true,
		}

		if m.IsGroup {
			item["type"] = "group"
		} else {
			p := g.ResolveMember(m)
			if p != nil {
				item["type"] = p.Type
				item["server"] = p.Server
				item["port"] = p.Port
			}
		}
		resp = append(resp, item)
	}
	return resp
}

// groupMemberNames returns the computed member names for a proxy group.
// This includes both manual proxies and subscription-derived proxies.
func groupMemberNames(g *config.ProxyGroup) []string {
	members := g.GetMembers()
	names := make([]string, 0, len(members))
	for _, m := range members {
		names = append(names, m.Name)
	}
	return names
}

func (s *AdminServer) apiGroups(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		groups, err := db.ListProxyGroups()
		if err != nil {
			httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		// Prefer runtime groups from RuleMatcher: they have resolver callbacks
		// attached, so GetMembers() returns the full list (manual + subscription).
		if matcher, merr := db.GetMatcher(); merr == nil && matcher != nil {
			for i, g := range groups {
				if rg := matcher.GetGroup(g.Name); rg != nil {
					groups[i] = rg
				}
			}
		}
		summaries := make([]map[string]interface{}, 0, len(groups))
		for _, g := range groups {
			summaries = append(summaries, map[string]interface{}{
				"name":                   g.Name,
				"enabled":                g.IsEnabled(),
				"type":                   g.Type,
				"proxies":                groupMemberNames(g),
				"manualProxies":          g.ManualProxies,
				"health-check-url":       g.HealthCheckURL,
				"health-check-interval":  g.HealthCheckInterval,
				"health-check-tolerance": g.HealthCheckTolerance,
				"lb-strategy":            g.LBStrategy,
				"subscription":           g.Subscription,
				"active-member":          g.ActiveMember,
				"subscription-filter":    g.SubscriptionFilter,
			})
		}
		jsonResponse(w, summaries)

	case http.MethodPost:
		var g config.ProxyGroup
		if err := json.NewDecoder(r.Body).Decode(&g); err != nil {
			httpError(w, "decode fail", http.StatusBadRequest)
			return
		}
		if g.Name == "" || g.Type == "" {
			httpError(w, "name and type required", http.StatusBadRequest)
			return
		}
		validTypes := map[string]bool{"select": true, "load-balance": true, "best": true, "fallback": true}
		if !validTypes[g.Type] {
			httpError(w, "type must be select/load-balance/best/fallback", http.StatusBadRequest)
			return
		}
		if len(g.Proxies) == 0 && g.Subscription == "" {
			httpError(w, "group must have at least one manual proxy or a subscription source", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		existing, _ := db.GetProxyGroup(g.Name)
		replaced := existing != nil

		// A GET→POST round-trip carries the FULL computed member list in
		// `proxies` (manual + subscription-derived). Persisting it verbatim
		// would固化 subscription-derived names as manual members, leaving
		// dangling references once the subscription changes. Subtract the
		// subscription-derived names reported by the runtime matcher before
		// persisting. The built-in frontend only sends manually selected
		// names, which never appear as FromSubscription, so it is unaffected.
		// make(0, len)+copy used to be make(0,len)+copy: a zero-length slice
		// makes copy() a no-op, silently wiping every manual member on save
		// (2026-11-30 QG incident: console group saves always lost members).
		g.ManualProxies = append([]string(nil), g.Proxies...)
		if matcher, merr := db.GetMatcher(); merr == nil && matcher != nil {
			lookupName := g.Name
			if existing != nil {
				lookupName = existing.Name
			}
			if rg := matcher.GetGroup(lookupName); rg != nil {
				subDerived := make(map[string]bool)
				for _, m := range rg.GetMembers() {
					if m.FromSubscription {
						subDerived[m.Name] = true
					}
				}
				if len(subDerived) > 0 {
					filtered := g.ManualProxies[:0]
					for _, name := range g.ManualProxies {
						if !subDerived[name] {
							filtered = append(filtered, name)
						}
					}
					g.ManualProxies = filtered
				}
			}
		}

		if existing != nil {
			// All ActiveMember writes go through the locked setter (D16).
			if g.Subscription != existing.Subscription {
				_ = g.SetActiveMember("")
			} else if g.ActiveMember == "" {
				_ = g.SetActiveMember(existing.ActiveMember)
			}
			if g.HealthCheckURL == "" {
				g.HealthCheckURL = existing.HealthCheckURL
			}
			if g.HealthCheckInterval == nil {
				g.HealthCheckInterval = existing.HealthCheckInterval
			}
			if g.HealthCheckTolerance == nil {
				g.HealthCheckTolerance = existing.HealthCheckTolerance
			}
			if g.LBStrategy == "" {
				g.LBStrategy = existing.LBStrategy
			}
			if g.SubscriptionFilter == "" {
				g.SubscriptionFilter = existing.SubscriptionFilter
			}
			g.CopyHealthFrom(existing)
		}

		if err := db.PutProxyGroup(&g); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		if replaced {
			util.LogModuleInfo("admin", "group updated: %s (%s)", g.Name, g.Type)
		} else {
			util.LogModuleInfo("admin", "group added: %s (%s)", g.Name, g.Type)
			w.WriteHeader(http.StatusCreated)
		}
		// Response uses manual proxies only here; the full computed member list
		// (including subscription members) is returned by subsequent GET /api/groups
		// after the RuleMatcher reload attaches resolver callbacks.
		jsonResponse(w, map[string]interface{}{
			"name":    g.Name,
			"type":    g.Type,
			"proxies": g.ManualProxies,
		})

	case http.MethodDelete:
		name := strings.TrimPrefix(r.URL.Path, "/api/groups/")
		if name == "" {
			httpError(w, "group name required", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		refs, err := s.findGroupReferences(name)
		if err != nil {
			s.mu.Unlock()
			httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if len(refs) > 0 {
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":      "group still referenced",
				"group":      name,
				"references": refs,
			})
			return
		}
		if err := db.DeleteProxyGroup(name); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		util.LogModuleInfo("admin", "group deleted: %s", name)
		jsonResponse(w, map[string]string{"status": "deleted"})
	}
}

// apiSubscriptions handles CRUD for top-level subscriptions.
func (s *AdminServer) apiSubscriptions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		subs, err := db.ListSubscriptions()
		if err != nil {
			httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		summaries := make([]map[string]interface{}, 0, len(subs))
		for _, sub := range subs {
			interval := 3600
			if sub.Interval != nil {
				interval = *sub.Interval
			}
			proxies := s.getSubscriptionProxies(sub.Name)
			nodeCount := len(proxies)
			summaries = append(summaries, map[string]interface{}{
				"name":       sub.Name,
				"url":        sub.URL,
				"interval":   interval,
				"enabled":    sub.IsEnabled(),
				"nodeCount":  nodeCount,
				"user-agent": sub.UserAgent,
			})
		}
		jsonResponse(w, summaries)

	case http.MethodPost:
		var req struct {
			Name      string `json:"name"`
			URL       string `json:"url"`
			Interval  *int   `json:"interval"`
			UserAgent string `json:"user-agent"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "decode fail", http.StatusBadRequest)
			return
		}
		if req.Name == "" || req.URL == "" {
			httpError(w, "name and url required", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		existing, _ := db.GetSubscription(req.Name)

		sub := config.Subscription{
			Name:      req.Name,
			URL:       req.URL,
			Interval:  req.Interval,
			UserAgent: req.UserAgent,
		}
		if sub.UserAgent == "" && existing != nil {
			sub.UserAgent = existing.UserAgent
		}
		if sub.Interval == nil {
			if existing != nil {
				sub.Interval = existing.Interval
			} else {
				v := 3600
				sub.Interval = &v
			}
		}

		// Preserve the node pool and provider DNS section from database if the
		// URL did not change. Editing interval/user-agent must not silently drop
		// the subscription-scoped DoH resolver.
		sub.SubProxies = make(map[string]*config.Proxy)
		if existing != nil && existing.URL == sub.URL {
			sub.DNS = existing.DNS
			sub.Overrides = existing.Overrides
			existingProxies, _ := db.GetSubscriptionNodes(sub.Name)
			if existingProxies != nil {
				sub.SubProxies = existingProxies
			}
		}

		replaced := existing != nil
		if err := db.PutSubscription(&sub); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		// Persist node pool to database
		if len(sub.SubProxies) > 0 {
			if err := db.PutSubscriptionNodes(sub.Name, sub.SubProxies); err != nil {
				util.LogModuleWarn("admin", "persist subscription nodes failed: %v", err)
			}
		}
		s.mu.Unlock()

		interval := 0
		if sub.Interval != nil {
			interval = *sub.Interval
		}
		if replaced {
			util.LogModuleInfo("admin", "subscription updated: %s", sub.Name)
		} else {
			util.LogModuleInfo("admin", "subscription added: %s", sub.Name)
			w.WriteHeader(http.StatusCreated)
		}
		jsonResponse(w, map[string]interface{}{
			"name":       sub.Name,
			"url":        sub.URL,
			"interval":   interval,
			"nodeCount":  len(sub.SubProxies),
			"user-agent": sub.UserAgent,
		})

	case http.MethodDelete:
		name := strings.TrimPrefix(r.URL.Path, "/api/subscriptions/")
		if name == "" {
			httpError(w, "subscription name required", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		// Check if any group references this subscription
		groups, _ := db.ListProxyGroups()
		for _, g := range groups {
			if g.Subscription == name {
				s.mu.Unlock()
				httpError(w, "subscription is referenced by group "+g.Name, http.StatusBadRequest)
				return
			}
		}

		if err := db.DeleteSubscription(name); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		util.LogModuleInfo("admin", "subscription deleted: %s", name)
		jsonResponse(w, map[string]string{"status": "deleted"})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiSubscriptionActions dispatches /api/subscriptions/{name}/... sub-paths.
func (s *AdminServer) apiSubscriptionActions(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/subscriptions/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		if len(parts) == 1 && parts[0] != "" && r.Method == http.MethodGet {
			s.apiSubscriptionDetail(w, parts[0])
			return
		}
		s.apiSubscriptions(w, r)
		return
	}
	name := parts[0]
	action := parts[1]

	switch action {
	case "refresh":
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if s.RefreshSubscription == nil {
			httpError(w, "subscription refresh not configured", http.StatusServiceUnavailable)
			return
		}
		if err := s.RefreshSubscription(name); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}

		nodeCount := 0
		proxies := s.getSubscriptionProxies(name)
		if proxies != nil {
			nodeCount = len(proxies)
		}
		jsonResponse(w, map[string]interface{}{
			"status":    "ok",
			"nodeCount": nodeCount,
		})

	case "toggle":
		if r.Method != http.MethodPatch {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.apiToggleSubscription(w, r)

	case "nodes":
		if len(parts) >= 4 && parts[len(parts)-1] == "options" {
			if r.Method != http.MethodPatch {
				httpError(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			// Node names may contain slashes; rejoin everything between
			// "nodes" and the trailing "options".
			nodeName := strings.Join(parts[2:len(parts)-1], "/")
			s.apiSubscriptionNodeOptions(w, r, name, nodeName)
			return
		}
		if r.Method != http.MethodGet {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Check subscription exists
		sub, err := db.GetSubscription(name)
		if err != nil || sub == nil {
			httpError(w, "subscription not found", http.StatusNotFound)
			return
		}
		// Get subscription nodes from database
		proxies := s.getSubscriptionProxies(name)
		if proxies == nil {
			proxies = make(map[string]*config.Proxy)
		}
		names := make([]string, 0, len(proxies))
		for n := range proxies {
			names = append(names, n)
		}
		sort.Strings(names)

		// Collect the latest health info from any runtime group that references
		// this subscription so the unified node viewer can show initial status.
		healthByNode := make(map[string]config.HealthInfo)
		groups, _ := db.ListProxyGroups()
		for _, g := range groups {
			if g.Subscription != name {
				continue
			}
			snap := g.HealthSnapshot()
			for _, nodeName := range names {
				key := "sub:" + nodeName
				h, ok := snap[key]
				if !ok {
					continue
				}
				if existing, ok2 := healthByNode[nodeName]; !ok2 || h.LastCheck.After(existing.LastCheck) {
					healthByNode[nodeName] = h
				}
			}
		}

		nodes := make([]map[string]interface{}, len(names))
		for i, n := range names {
			p := proxies[n]
			h := healthByNode[n]
			ov := sub.Overrides[n]
			nodes[i] = map[string]interface{}{
				"name":            n,
				"type":            p.Type,
				"server":          p.Server,
				"port":            p.Port,
				"fields":          proxyProtocolFields(p.WithOverride(ov)),
				"alive":           h.Alive,
				"latencyMs":       h.Latency.Milliseconds(),
				"lastCheck":       h.LastCheck,
				"lastError":       h.LastError,
				"smoothLatencyMs": h.SmoothLatency.Milliseconds(),
				"jitterMs":        h.Jitter.Milliseconds(),
				"successRate":     h.SuccessRate,
				"checkMode":       h.CheckMode,
				"linkOptions":     linkOptionsOf(p.WithOverride(ov)),
				"overrides":       linkOverrideState(ov),
			}
		}
		jsonResponse(w, nodes)

	case "health-check":
		if r.Method != http.MethodPost {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if len(parts) < 3 {
			httpError(w, "node name required", http.StatusBadRequest)
			return
		}
		if s.CheckSubscriptionHealth == nil {
			httpError(w, "subscription health check not configured", http.StatusServiceUnavailable)
			return
		}
		nodeName := parts[2]
		checkURL := r.URL.Query().Get("url")
		info, err := s.CheckSubscriptionHealth(name, nodeName, checkURL)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		jsonResponse(w, map[string]interface{}{
			"alive":           info.Alive,
			"latencyMs":       info.Latency.Milliseconds(),
			"lastCheck":       info.LastCheck,
			"lastError":       info.LastError,
			"smoothLatencyMs": info.SmoothLatency.Milliseconds(),
			"jitterMs":        info.Jitter.Milliseconds(),
			"successRate":     info.SuccessRate,
			"checkMode":       info.CheckMode,
		})

	default:
		httpError(w, "invalid subscription action", http.StatusBadRequest)
	}
}

// apiSubscriptionDetail returns one subscription's metadata (used by the
// inline expanded row on the Subscriptions page).
func (s *AdminServer) apiSubscriptionDetail(w http.ResponseWriter, name string) {
	sub, err := db.GetSubscription(name)
	if err != nil || sub == nil {
		httpError(w, "subscription not found", http.StatusNotFound)
		return
	}
	interval := 3600
	if sub.Interval != nil {
		interval = *sub.Interval
	}
	var dns map[string]interface{}
	if sub.DNS != nil {
		dns = map[string]interface{}{
			"proxy-server-nameserver": sub.DNS.ProxyServerNameserver,
			"default-nameserver":      sub.DNS.DefaultNameserver,
			"nameserver":              sub.DNS.Nameserver,
		}
	}
	jsonResponse(w, map[string]interface{}{
		"name":       sub.Name,
		"url":        sub.URL,
		"interval":   interval,
		"enabled":    sub.IsEnabled(),
		"user-agent": sub.UserAgent,
		"nodeCount":  len(s.getSubscriptionProxies(sub.Name)),
		"dns":        dns,
	})
}

func (s *AdminServer) apiToggleSubscription(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/subscriptions/")
	parts := strings.Split(path, "/")
	if len(parts) < 1 || parts[0] == "" {
		httpError(w, "subscription name required", http.StatusBadRequest)
		return
	}
	name := parts[0]
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	sub, err := db.GetSubscription(name)
	if err != nil || sub == nil {
		httpError(w, "subscription not found", http.StatusNotFound)
		return
	}
	sub.Enabled = &body.Enabled
	if err := db.PutSubscription(sub); err != nil {
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	interval := 0
	if sub.Interval != nil {
		interval = *sub.Interval
	}
	nodeCount := 0
	proxies := s.getSubscriptionProxies(sub.Name)
	if proxies != nil {
		nodeCount = len(proxies)
	}
	jsonResponse(w, map[string]interface{}{
		"name":       sub.Name,
		"enabled":    sub.IsEnabled(),
		"url":        sub.URL,
		"interval":   interval,
		"nodeCount":  nodeCount,
		"user-agent": sub.UserAgent,
	})
}

// apiSubscriptionNodeOptions sets or clears the local link overrides for one
// subscription node. Only the keys present in the body are touched; a key with
// a null value clears that override so the node follows the published value
// again. Writing the subscription triggers the matcher watcher, which rebuilds
// the node pool with the new overrides immediately.
func (s *AdminServer) apiSubscriptionNodeOptions(w http.ResponseWriter, r *http.Request, subName, nodeName string) {
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpError(w, "decode fail", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	sub, err := db.GetSubscription(subName)
	if err != nil || sub == nil {
		httpError(w, "subscription not found", http.StatusNotFound)
		return
	}
	proxies, err := db.GetSubscriptionNodes(subName)
	if err != nil {
		httpError(w, "load fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	p, ok := proxies[nodeName]
	if !ok || p == nil {
		httpError(w, "node not found", http.StatusNotFound)
		return
	}

	ov := sub.Overrides[nodeName]
	for key, raw := range body {
		var target **bool
		switch key {
		case "p2p":
			target = &ov.P2P
		case "p2p-udp":
			target = &ov.P2PUDP
		case "p2p-identity-optional":
			target = &ov.P2PIdentityOptional
		case "v2":
			target = &ov.V2
		case "udp":
			target = &ov.UDP
		default:
			httpError(w, "unknown option: "+key, http.StatusBadRequest)
			return
		}
		if len(raw) == 0 || string(raw) == "null" {
			*target = nil
			continue
		}
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			httpError(w, "option "+key+" must be bool or null", http.StatusBadRequest)
			return
		}
		*target = &v
	}

	sub.SetNodeOverride(nodeName, &ov)
	if err := db.PutSubscription(sub); err != nil {
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	util.LogModuleInfo("admin", "subscription %s node %s overrides: %+v", subName, nodeName, ov)

	jsonResponse(w, map[string]interface{}{
		"name":        nodeName,
		"linkOptions": linkOptionsOf(p.WithOverride(ov)),
		"overrides":   linkOverrideState(ov),
	})
}

// linkOptionsOf reports the effective on/off state of the four link switches.
func linkOptionsOf(p *config.Proxy) map[string]bool {
	return map[string]bool{
		"udp":                   p != nil && p.UDP != nil && *p.UDP,
		"p2p":                   p != nil && p.P2P != nil && *p.P2P,
		"p2p-udp":               p != nil && p.P2PUDP != nil && *p.P2PUDP,
		"p2p-identity-optional": p.IsP2PIdentityOptional(),
		"v2":                    p != nil && p.V2,
	}
}

// linkOverrideState lists only the fields that are locally forced.
func linkOverrideState(ov config.LinkOverride) map[string]bool {
	state := make(map[string]bool)
	if ov.P2P != nil {
		state["p2p"] = *ov.P2P
	}
	if ov.P2PUDP != nil {
		state["p2p-udp"] = *ov.P2PUDP
	}
	if ov.P2PIdentityOptional != nil {
		state["p2p-identity-optional"] = *ov.P2PIdentityOptional
	}
	if ov.V2 != nil {
		state["v2"] = *ov.V2
	}
	if ov.UDP != nil {
		state["udp"] = *ov.UDP
	}
	return state
}

func (s *AdminServer) apiHealth(w http.ResponseWriter, r *http.Request) {
	snapshot := s.stats.GetSnapshot()
	jsonResponse(w, snapshot["healthData"])
}

// reverseConfigHelpers (used by apiReverse and apiReverseItem)

func (s *AdminServer) getSubscriptionProxies(subName string) map[string]*config.Proxy {
	proxies, err := db.GetSubscriptionNodes(subName)
	if err != nil {
		return nil
	}
	return proxies
}

// currentReverseConfigs returns the active reverse config list from the database.
func (s *AdminServer) currentReverseConfigs() []*config.ReverseConfig {
	configs, err := db.ListReverseConfigs()
	if err != nil {
		return []*config.ReverseConfig{}
	}
	return configs
}

func cleanReverseName(n string) string {
	n = strings.TrimSpace(n)
	n = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == '#' || r == '?' {
			return '-'
		}
		return r
	}, n)
	return n
}

func uniqueReverseName(base string, configs []*config.ReverseConfig) string {
	names := make(map[string]bool)
	for _, c := range configs {
		if c != nil {
			names[c.Name] = true
		}
	}
	candidate := base
	if !names[candidate] {
		return candidate
	}
	for i := 1; i < 1000; i++ {
		candidate = fmt.Sprintf("%s-%d", base, i)
		if !names[candidate] {
			return candidate
		}
	}
	return base + "-x"
}

func hasReverseName(configs []*config.ReverseConfig, name string) bool {
	for _, c := range configs {
		if c != nil && c.Name == name {
			return true
		}
	}
	return false
}

// validateReverseConfig normalizes and validates a reverse config from the UI.
func (s *AdminServer) validateReverseConfig(rc *config.ReverseConfig) error {
	rc.Name = cleanReverseName(rc.Name)
	if rc.Name == "" {
		return fmt.Errorf("config name is required")
	}
	if rc.RegistryProxy == "" {
		return fmt.Errorf("registry proxy is required")
	}
	if rc.ListenerProto == "" {
		rc.ListenerProto = "socks5"
	}
	if rc.ReconnectInterval <= 0 {
		rc.ReconnectInterval = 10
	}
	if rc.ListenerProto == "direct" {
		if rc.TargetAddress == "" {
			return fmt.Errorf("direct listener requires target-address")
		}
		host, portStr, err := net.SplitHostPort(rc.TargetAddress)
		if err != nil {
			return fmt.Errorf("invalid target-address: %w", err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port <= 0 {
			return fmt.Errorf("invalid target-address port")
		}
		rc.DirectDstHost = host
		rc.DirectDstPort = port
	} else {
		rc.DirectDstHost = ""
		rc.DirectDstPort = 0
	}
	return nil
}

func (s *AdminServer) apiReverse(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		jsonResponse(w, s.reverseEventPayload(s.currentReverseConfigs()))

	case http.MethodPost:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			httpError(w, "read body fail", http.StatusBadRequest)
			return
		}

		var rc config.ReverseConfig
		if err := json.Unmarshal(body, &rc); err != nil {
			httpError(w, "parse config fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := s.validateReverseConfig(&rc); err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}

		configs := s.currentReverseConfigs()
		rc.Name = uniqueReverseName(rc.Name, configs)

		s.mu.Lock()
		// Assign a seq number if not provided.
		if rc.Seq <= 0 {
			used := make(map[int]bool)
			for _, existing := range configs {
				if existing.Seq > 0 {
					used[existing.Seq] = true
				}
			}
			next := 1
			for used[next] {
				next++
			}
			rc.Seq = next
		}

		if err := db.PutReverseConfig(&rc); err != nil {
			s.mu.Unlock()
			httpError(w, "save config fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()

		if s.OnReverseConfigUpdate != nil {
			if err := s.OnReverseConfigUpdate(nil, &rc); err != nil {
				util.LogModuleWarn("admin", "reverse config start after create failed: %v", err)
			}
		}
		util.LogModuleInfo("admin", "reverse config created: %s", rc.Name)
		jsonResponse(w, &rc)

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *AdminServer) apiReverseItem(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/reverse/")
	if strings.HasSuffix(name, "/toggle") {
		name = cleanReverseName(strings.TrimSuffix(name, "/toggle"))
		if name == "" {
			httpError(w, "name required", http.StatusBadRequest)
			return
		}
		s.apiReverseToggle(w, r, name)
		return
	}
	name = cleanReverseName(name)
	if name == "" {
		httpError(w, "name required", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			httpError(w, "read body fail", http.StatusBadRequest)
			return
		}

		var rc config.ReverseConfig
		if err := json.Unmarshal(body, &rc); err != nil {
			httpError(w, "parse config fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := s.validateReverseConfig(&rc); err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		oldRc, err := db.GetReverseConfig(name)
		if err != nil || oldRc == nil {
			s.mu.Unlock()
			httpError(w, "reverse config not found", http.StatusNotFound)
			return
		}
		oldCopy := *oldRc

		if err := db.PutReverseConfig(&rc); err != nil {
			s.mu.Unlock()
			httpError(w, "save config fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()

		if s.OnReverseConfigUpdate != nil {
			if err := s.OnReverseConfigUpdate(&oldCopy, &rc); err != nil {
				util.LogModuleWarn("admin", "reverse config update callback failed: %v", err)
			}
		}
		util.LogModuleInfo("admin", "reverse config updated: %s", rc.Name)
		jsonResponse(w, true)

	case http.MethodDelete:
		s.mu.Lock()
		removedConfig, err := db.GetReverseConfig(name)
		if err != nil || removedConfig == nil {
			s.mu.Unlock()
			httpError(w, "reverse config not found", http.StatusNotFound)
			return
		}

		if err := db.DeleteReverseConfig(name); err != nil {
			s.mu.Unlock()
			httpError(w, "save config fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()

		if s.OnReverseConfigUpdate != nil {
			if err := s.OnReverseConfigUpdate(removedConfig, nil); err != nil {
				util.LogModuleWarn("admin", "reverse config delete callback failed: %v", err)
			}
		}
		util.LogModuleInfo("admin", "reverse config deleted: %s", name)
		jsonResponse(w, map[string]string{"status": "ok"})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *AdminServer) apiReverseToggle(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodPatch {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, "parse fail", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	existing, err := db.GetReverseConfig(name)
	if err != nil || existing == nil {
		s.mu.Unlock()
		httpError(w, "reverse config not found", http.StatusNotFound)
		return
	}
	oldCopy := *existing
	existing.Enabled = req.Enabled

	if err := db.PutReverseConfig(existing); err != nil {
		s.mu.Unlock()
		httpError(w, "save config fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.mu.Unlock()

	if s.OnReverseConfigUpdate != nil {
		if err := s.OnReverseConfigUpdate(&oldCopy, existing); err != nil {
			util.LogModuleWarn("admin", "reverse config toggle callback failed: %v", err)
		}
	}
	util.LogModuleInfo("admin", "reverse config %s toggled: enabled=%v", name, req.Enabled)
	jsonResponse(w, true)
}

func (s *AdminServer) apiReverseBindings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if s.GetReverseBindings == nil {
			jsonResponse(w, []interface{}{})
			return
		}
		bindings := s.GetReverseBindings()
		if bindings == nil {
			bindings = []server.PortBinding{}
		}
		jsonResponse(w, bindings)
	case http.MethodDelete:
		path := strings.TrimPrefix(r.URL.Path, "/api/reverse/bindings/")
		parts := strings.Split(path, "/")
		if len(parts) != 2 {
			httpError(w, "invalid path", http.StatusBadRequest)
			return
		}
		reverseID := parts[0]
		if reverseID == "" {
			httpError(w, "reverseID required", http.StatusBadRequest)
			return
		}
		seq, err := strconv.Atoi(parts[1])
		if err != nil || seq < 0 {
			httpError(w, "invalid seq", http.StatusBadRequest)
			return
		}
		if s.ForceRemoveBinding == nil {
			httpError(w, "not available", http.StatusServiceUnavailable)
			return
		}
		if err := s.ForceRemoveBinding(reverseID, seq); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		jsonResponse(w, map[string]string{"status": "ok"})
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *AdminServer) apiP2P(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if p2p.GlobalP2PManager == nil {
		jsonResponse(w, map[string]interface{}{"peers": []interface{}{}})
		return
	}
	jsonResponse(w, map[string]interface{}{
		"peers": p2p.GlobalP2PManager.GetPeers(),
	})
}

// apiP2PFairQ is a lab-only switch for per-flow fair queueing at lane
// granularity. GET reports state; POST/PUT toggles it.
func (s *AdminServer) apiP2PFairQ(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		jsonResponse(w, map[string]interface{}{"enabled": p2p.LaneFairQEnabled()})
	case http.MethodPost, http.MethodPut:
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		p2p.SetLaneFairQEnabled(req.Enabled)
		util.LogModuleInfo("admin", "lane fairq enabled=%v", req.Enabled)
		jsonResponse(w, map[string]interface{}{"enabled": p2p.LaneFairQEnabled()})
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiP2PPacing is a lab-only switch for lane-level async shaping. It is not
// exposed in the console; GET reports the runtime state, POST/PUT toggles it.
func (s *AdminServer) apiP2PPacing(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		jsonResponse(w, map[string]interface{}{"enabled": p2p.LanePacingEnabled()})
	case http.MethodPost, http.MethodPut:
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		p2p.SetLanePacingEnabled(req.Enabled)
		util.LogModuleInfo("admin", "lane pacing enabled=%v", req.Enabled)
		jsonResponse(w, map[string]interface{}{"enabled": p2p.LanePacingEnabled()})
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiDatabase provides generic CRUD operations on the database
// GET /api/db/<bucket>/<key> - get a specific key
// GET /api/db/<bucket> - list all keys in a bucket
// POST /api/db/<bucket>/<key> - create/update a key (body is the value)
// DELETE /api/db/<bucket>/<key> - delete a key
// debugBuckets is the read-only allowlist for the debug database browser.
// Credentials and runtime secrets are intentionally excluded.
var debugBuckets = map[string]bool{
	"proxies":            true,
	"proxy-groups":       true,
	"subscriptions":      true,
	"subscription-nodes": true,
	"rules":              true,
	"mappings":           true,
	"resolvers":          true,
	"reverse-configs":    true,
	"bindings":           true,
	"port-range-config":  true,
	"tun-config":         true,
	"mesh-config":        true,
	"versions":           true,
	"logs":               true,
	"webhooks":           true,
}

func (s *AdminServer) apiDatabase(w http.ResponseWriter, r *http.Request) {
	// Disabled unless --enable-debug-api was passed.
	if !s.debugAPI.Load() {
		http.NotFound(w, r)
		return
	}
	// Read-only: writes go through business APIs or offline tools.
	if r.Method != http.MethodGet {
		httpError(w, "debug database API is read-only", http.StatusForbidden)
		return
	}

	// Parse path: /api/db/<bucket>[/<key>]
	path := strings.TrimPrefix(r.URL.Path, "/api/db/")
	parts := strings.SplitN(path, "/", 2)

	if len(parts) == 0 || parts[0] == "" {
		httpError(w, "bucket name required", http.StatusBadRequest)
		return
	}

	bucket := parts[0]
	if !debugBuckets[bucket] {
		httpError(w, "bucket not allowed", http.StatusForbidden)
		return
	}
	key := ""
	if len(parts) > 1 {
		key = parts[1]
	}

	switch r.Method {
	case http.MethodGet:
		if key == "" {
			// List all keys in bucket
			s.apiDatabaseList(w, bucket)
		} else {
			// Get specific key
			s.apiDatabaseGet(w, bucket, key)
		}
	case http.MethodPost:
		if key == "" {
			httpError(w, "key required for POST", http.StatusBadRequest)
			return
		}
		s.apiDatabaseSet(w, bucket, key, r)
	case http.MethodDelete:
		if key == "" {
			httpError(w, "key required for DELETE", http.StatusBadRequest)
			return
		}
		s.apiDatabaseDelete(w, bucket, key)
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *AdminServer) apiDatabaseList(w http.ResponseWriter, bucket string) {
	keys, err := db.ListBucketKeys(bucket)
	if err != nil {
		httpError(w, fmt.Sprintf("list bucket failed: %v", err), http.StatusInternalServerError)
		return
	}
	const maxKeys = 1000
	truncated := false
	if len(keys) > maxKeys {
		keys = keys[:maxKeys]
		truncated = true
	}
	jsonResponse(w, map[string]interface{}{
		"bucket":    bucket,
		"keys":      keys,
		"count":     len(keys),
		"truncated": truncated,
	})
}

func (s *AdminServer) apiDatabaseGet(w http.ResponseWriter, bucket, key string) {
	value, err := db.GetRawKeyValue(bucket, key)
	if err != nil {
		if err == db.ErrNotFound {
			httpError(w, "key not found", http.StatusNotFound)
			return
		}
		httpError(w, fmt.Sprintf("get key failed: %v", err), http.StatusInternalServerError)
		return
	}

	// Try to parse as JSON for pretty display
	var jsonValue interface{}
	if err := json.Unmarshal(value, &jsonValue); err == nil {
		jsonResponse(w, map[string]interface{}{
			"bucket": bucket,
			"key":    key,
			"value":  jsonValue,
		})
	} else {
		// Return as string
		jsonResponse(w, map[string]interface{}{
			"bucket": bucket,
			"key":    key,
			"value":  string(value),
		})
	}
}

func (s *AdminServer) apiDatabaseSet(w http.ResponseWriter, bucket, key string, r *http.Request) {
	// Read request body as the value
	body, err := io.ReadAll(r.Body)
	if err != nil {
		httpError(w, fmt.Sprintf("read body failed: %v", err), http.StatusBadRequest)
		return
	}

	if err := db.PutRawKeyValue(bucket, key, body); err != nil {
		httpError(w, fmt.Sprintf("set key failed: %v", err), http.StatusInternalServerError)
		return
	}

	jsonResponse(w, map[string]interface{}{
		"success": true,
		"bucket":  bucket,
		"key":     key,
		"size":    len(body),
	})
}

func (s *AdminServer) apiDatabaseDelete(w http.ResponseWriter, bucket, key string) {
	if err := db.DeleteKeyValue(bucket, key); err != nil {
		httpError(w, fmt.Sprintf("delete key failed: %v", err), http.StatusInternalServerError)
		return
	}

	jsonResponse(w, map[string]interface{}{
		"success": true,
		"bucket":  bucket,
		"key":     key,
	})
}

func (s *AdminServer) apiMesh(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/mesh")
	switch {
	case path == "" || path == "/":
		s.apiMeshGet(w, r)
	case path == "/config":
		s.apiMeshConfigPatch(w, r)
	case path == "/gossip":
		s.apiMeshGossipPost(w, r)
	case path == "/topology":
		s.apiMeshTopologyGet(w, r)
	default:
		httpError(w, "not found", http.StatusNotFound)
	}
}

func (s *AdminServer) apiMeshGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if mesh.GlobalMeshManager == nil {
		jsonResponse(w, map[string]interface{}{"enabled": false})
		return
	}
	result := mesh.GlobalMeshManager.GetStatus()
	result["topology"] = mesh.GlobalMeshManager.GetTopology()
	result["routes"] = mesh.GlobalMeshManager.GetRouteTree()
	result["domainRoutes"] = mesh.GlobalMeshManager.GetDomainRoutes()
	result["peers"] = mesh.GlobalMeshManager.GetPeers()
	result["linkNICStats"] = mesh.GlobalMeshManager.GetLinkNICStats()
	result["bestPaths"] = mesh.GlobalMeshManager.GetBestPaths()
	peerChannelDrops, meshInboundDrops := mesh.GlobalMeshManager.GetChannelDropStats()
	tunWriteDrops, nicTxDrops := mesh.GlobalMeshManager.GetNetstackDropStats()
	result["channelDropStats"] = map[string]interface{}{
		"peers":            peerChannelDrops,
		"meshInboundDrops": meshInboundDrops,
		"tunWriteDrops":    tunWriteDrops,
		"nicTxDrops":       nicTxDrops,
	}
	result["tcpStats"] = mesh.GlobalMeshManager.GetNetstackTCPStats()
	result["tcpFlowDebug"] = mesh.GlobalMeshManager.GetNetstackTCPFlowDebug()
	result["tcpFlowDSACKSum"] = mesh.GlobalMeshManager.GetNetstackTCPFlowDSACKSum()
	if cidr := mesh.GetMeshCIDR(); cidr != nil {
		result["meshCIDR"] = cidr.String()
	}
	jsonResponse(w, result)
}

func (s *AdminServer) apiMeshConfigPatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if mesh.GlobalMeshManager == nil {
		httpError(w, "mesh not configured", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		NodeID         string   `json:"node-id"`
		DomainSuffixes []string `json:"domainSuffixes"`
		Advertise      []string `json:"advertise"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
		return
	}
	for i, cidr := range req.Advertise {
		_, ipNet, err := net.ParseCIDR(cidr)
		if err != nil {
			httpError(w, "invalid CIDR: "+cidr, http.StatusBadRequest)
			return
		}
		// Store the canonical network form so two nodes advertising the same
		// network through different host-bit spellings share one route entry.
		req.Advertise[i] = ipNet.String()
	}

	s.mu.Lock()
	meshCfg, _ := db.GetMeshConfig()
	if meshCfg != nil {
		if req.NodeID != "" {
			// 身份已部署：nodeID 由证书 CN 决定（设计 D3），改名走换证流程。
			if id := identity.Current(); id != nil && req.NodeID != id.NodeID {
				s.mu.Unlock()
				httpError(w, "identity/ 已部署：nodeID 由证书 CN（"+id.NodeID+"）决定，改名请走换证流程", http.StatusBadRequest)
				return
			}
			meshCfg.NodeID = req.NodeID
		}
		meshCfg.DomainSuffixes = req.DomainSuffixes
		meshCfg.Advertise = req.Advertise
		// Wholesale replacement invalidates parked IDs: backfill stable IDs for
		// the new list, then drop disabled markers that no longer point at an
		// entry.
		meshCfg.EnsureEntryIDs()
		meshCfg.PruneDisabledEntryIDs()
	}
	if err := db.PutMeshConfig(meshCfg); err != nil {
		s.mu.Unlock()
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}
	domainSuffixes, advertise := req.DomainSuffixes, req.Advertise
	if meshCfg != nil {
		domainSuffixes, advertise = meshCfg.ActiveDomainSuffixes(), meshCfg.ActiveAdvertise()
	}
	mesh.GlobalMeshManager.UpdateConfig(domainSuffixes, advertise)
	s.mu.Unlock()

	util.LogModuleInfo("admin", "mesh config updated: domainSuffixes=%v advertise=%v", req.DomainSuffixes, req.Advertise)
	jsonResponse(w, map[string]interface{}{"ok": true})
}

func (s *AdminServer) apiMeshGossipPost(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if mesh.GlobalMeshManager == nil {
		httpError(w, "mesh not configured", http.StatusServiceUnavailable)
		return
	}
	mesh.GlobalMeshManager.TriggerGossip()
	jsonResponse(w, map[string]interface{}{"ok": true})
}

func (s *AdminServer) apiMeshTopologyGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if mesh.GlobalMeshManager == nil {
		jsonResponse(w, map[string]interface{}{"enabled": false, "nodes": []interface{}{}, "edges": []interface{}{}})
		return
	}
	result := mesh.GlobalMeshManager.GetFullTopology()
	result["enabled"] = true
	jsonResponse(w, result)
}

// apiMeshDomainSuffixes handles GET/POST for /api/mesh/domain-suffixes
func (s *AdminServer) apiMeshDomainSuffixes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		meshCfg, _ := db.GetMeshConfig()
		if meshCfg == nil {
			jsonResponse(w, []interface{}{})
			return
		}
		if meshCfg.EnsureEntryIDs() {
			_ = db.PutMeshConfig(meshCfg)
		}
		out := make([]map[string]interface{}, 0, len(meshCfg.DomainSuffixes))
		for i, suffix := range meshCfg.DomainSuffixes {
			id := meshCfg.DomainSuffixIDs[i]
			out = append(out, map[string]interface{}{
				"id":      id,
				"suffix":  suffix,
				"enabled": meshCfg.DomainSuffixEntryEnabled(id),
			})
		}
		jsonResponse(w, out)

	case http.MethodPost:
		var req struct {
			Suffix string `json:"suffix"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.Suffix == "" {
			httpError(w, "suffix required", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		meshCfg, _ := db.GetMeshConfig()
		if meshCfg == nil {
			s.mu.Unlock()
			httpError(w, "mesh config not found", http.StatusNotFound)
			return
		}
		meshCfg.EnsureEntryIDs()
		meshCfg.NextMeshEntryID++
		meshCfg.DomainSuffixes = append(meshCfg.DomainSuffixes, req.Suffix)
		meshCfg.DomainSuffixIDs = append(meshCfg.DomainSuffixIDs, meshCfg.NextMeshEntryID)
		id := meshCfg.NextMeshEntryID
		if err := db.PutMeshConfig(meshCfg); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if mesh.GlobalMeshManager != nil {
			mesh.GlobalMeshManager.UpdateConfig(meshCfg.ActiveDomainSuffixes(), meshCfg.ActiveAdvertise())
		}
		s.mu.Unlock()

		util.LogModuleInfo("admin", "mesh domain-suffix added: id=%d suffix=%s", id, req.Suffix)
		jsonResponse(w, map[string]interface{}{"ok": true, "id": id})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiMeshDomainSuffixItem handles PUT/DELETE for /api/mesh/domain-suffixes/:id
func (s *AdminServer) apiMeshDomainSuffixItem(w http.ResponseWriter, r *http.Request) {
	idStr := strings.TrimPrefix(r.URL.Path, "/api/mesh/domain-suffixes/")
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		httpError(w, "invalid id", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodPut:
		var req struct {
			Suffix  string `json:"suffix"`
			Enabled *bool  `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.Suffix == "" && req.Enabled == nil {
			httpError(w, "suffix or enabled required", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		meshCfg, _ := db.GetMeshConfig()
		if meshCfg == nil {
			s.mu.Unlock()
			httpError(w, "mesh config not found", http.StatusNotFound)
			return
		}
		meshCfg.EnsureEntryIDs()
		index := meshCfg.DomainSuffixIndexByID(id)
		if index < 0 {
			s.mu.Unlock()
			httpError(w, "id not found", http.StatusNotFound)
			return
		}
		if req.Suffix != "" {
			meshCfg.DomainSuffixes[index] = req.Suffix
		}
		if req.Enabled != nil {
			meshCfg.SetDomainSuffixEntryEnabled(id, *req.Enabled)
		}
		if err := db.PutMeshConfig(meshCfg); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if mesh.GlobalMeshManager != nil {
			mesh.GlobalMeshManager.UpdateConfig(meshCfg.ActiveDomainSuffixes(), meshCfg.ActiveAdvertise())
		}
		savedSuffix := meshCfg.DomainSuffixes[index]
		enabled := meshCfg.DomainSuffixEntryEnabled(id)
		s.mu.Unlock()

		util.LogModuleInfo("admin", "mesh domain-suffix updated: id=%d suffix=%s enabled=%v", id, savedSuffix, enabled)
		jsonResponse(w, map[string]interface{}{"ok": true})

	case http.MethodDelete:
		s.mu.Lock()
		meshCfg, _ := db.GetMeshConfig()
		if meshCfg == nil {
			s.mu.Unlock()
			httpError(w, "mesh config not found", http.StatusNotFound)
			return
		}
		meshCfg.EnsureEntryIDs()
		index := meshCfg.DomainSuffixIndexByID(id)
		if index < 0 {
			s.mu.Unlock()
			httpError(w, "id not found", http.StatusNotFound)
			return
		}
		meshCfg.SetDomainSuffixEntryEnabled(id, true)
		meshCfg.DomainSuffixes = append(meshCfg.DomainSuffixes[:index], meshCfg.DomainSuffixes[index+1:]...)
		meshCfg.DomainSuffixIDs = append(meshCfg.DomainSuffixIDs[:index], meshCfg.DomainSuffixIDs[index+1:]...)
		if err := db.PutMeshConfig(meshCfg); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if mesh.GlobalMeshManager != nil {
			mesh.GlobalMeshManager.UpdateConfig(meshCfg.ActiveDomainSuffixes(), meshCfg.ActiveAdvertise())
		}
		s.mu.Unlock()

		util.LogModuleInfo("admin", "mesh domain-suffix deleted: id=%d", id)
		jsonResponse(w, map[string]interface{}{"ok": true})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiMeshAdvertise handles GET/POST for /api/mesh/advertise
func (s *AdminServer) apiMeshAdvertise(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		meshCfg, _ := db.GetMeshConfig()
		if meshCfg == nil {
			jsonResponse(w, []interface{}{})
			return
		}
		if meshCfg.EnsureEntryIDs() {
			_ = db.PutMeshConfig(meshCfg)
		}
		out := make([]map[string]interface{}, 0, len(meshCfg.Advertise))
		for i, cidr := range meshCfg.Advertise {
			id := meshCfg.AdvertiseIDs[i]
			out = append(out, map[string]interface{}{
				"id":      id,
				"cidr":    cidr,
				"enabled": meshCfg.AdvertiseEntryEnabled(id),
			})
		}
		jsonResponse(w, out)

	case http.MethodPost:
		var req struct {
			CIDR string `json:"cidr"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		_, ipNet, err := net.ParseCIDR(req.CIDR)
		if err != nil {
			httpError(w, "invalid CIDR: "+req.CIDR, http.StatusBadRequest)
			return
		}
		req.CIDR = ipNet.String()

		s.mu.Lock()
		meshCfg, _ := db.GetMeshConfig()
		if meshCfg == nil {
			s.mu.Unlock()
			httpError(w, "mesh config not found", http.StatusNotFound)
			return
		}
		meshCfg.EnsureEntryIDs()
		meshCfg.NextMeshEntryID++
		meshCfg.Advertise = append(meshCfg.Advertise, req.CIDR)
		meshCfg.AdvertiseIDs = append(meshCfg.AdvertiseIDs, meshCfg.NextMeshEntryID)
		id := meshCfg.NextMeshEntryID
		if err := db.PutMeshConfig(meshCfg); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if mesh.GlobalMeshManager != nil {
			mesh.GlobalMeshManager.UpdateConfig(meshCfg.ActiveDomainSuffixes(), meshCfg.ActiveAdvertise())
		}
		s.mu.Unlock()

		util.LogModuleInfo("admin", "mesh advertise added: id=%d cidr=%s", id, req.CIDR)
		jsonResponse(w, map[string]interface{}{"ok": true, "id": id})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiMeshAdvertiseItem handles PUT/DELETE for /api/mesh/advertise/:id
func (s *AdminServer) apiMeshAdvertiseItem(w http.ResponseWriter, r *http.Request) {
	idStr := strings.TrimPrefix(r.URL.Path, "/api/mesh/advertise/")
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		httpError(w, "invalid id", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodPut:
		var req struct {
			CIDR    string `json:"cidr"`
			Enabled *bool  `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.CIDR == "" && req.Enabled == nil {
			httpError(w, "cidr or enabled required", http.StatusBadRequest)
			return
		}
		if req.CIDR != "" {
			_, ipNet, err := net.ParseCIDR(req.CIDR)
			if err != nil {
				httpError(w, "invalid CIDR: "+req.CIDR, http.StatusBadRequest)
				return
			}
			req.CIDR = ipNet.String()
		}

		s.mu.Lock()
		meshCfg, _ := db.GetMeshConfig()
		if meshCfg == nil {
			s.mu.Unlock()
			httpError(w, "mesh config not found", http.StatusNotFound)
			return
		}
		meshCfg.EnsureEntryIDs()
		index := meshCfg.AdvertiseIndexByID(id)
		if index < 0 {
			s.mu.Unlock()
			httpError(w, "id not found", http.StatusNotFound)
			return
		}
		if req.CIDR != "" {
			meshCfg.Advertise[index] = req.CIDR
		}
		if req.Enabled != nil {
			meshCfg.SetAdvertiseEntryEnabled(id, *req.Enabled)
		}
		if err := db.PutMeshConfig(meshCfg); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if mesh.GlobalMeshManager != nil {
			mesh.GlobalMeshManager.UpdateConfig(meshCfg.ActiveDomainSuffixes(), meshCfg.ActiveAdvertise())
		}
		savedCIDR := meshCfg.Advertise[index]
		enabled := meshCfg.AdvertiseEntryEnabled(id)
		s.mu.Unlock()

		util.LogModuleInfo("admin", "mesh advertise updated: id=%d cidr=%s enabled=%v", id, savedCIDR, enabled)
		jsonResponse(w, map[string]interface{}{"ok": true})

	case http.MethodDelete:
		s.mu.Lock()
		meshCfg, _ := db.GetMeshConfig()
		if meshCfg == nil {
			s.mu.Unlock()
			httpError(w, "mesh config not found", http.StatusNotFound)
			return
		}
		meshCfg.EnsureEntryIDs()
		index := meshCfg.AdvertiseIndexByID(id)
		if index < 0 {
			s.mu.Unlock()
			httpError(w, "id not found", http.StatusNotFound)
			return
		}
		meshCfg.SetAdvertiseEntryEnabled(id, true)
		meshCfg.Advertise = append(meshCfg.Advertise[:index], meshCfg.Advertise[index+1:]...)
		meshCfg.AdvertiseIDs = append(meshCfg.AdvertiseIDs[:index], meshCfg.AdvertiseIDs[index+1:]...)
		if err := db.PutMeshConfig(meshCfg); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if mesh.GlobalMeshManager != nil {
			mesh.GlobalMeshManager.UpdateConfig(meshCfg.ActiveDomainSuffixes(), meshCfg.ActiveAdvertise())
		}
		s.mu.Unlock()

		util.LogModuleInfo("admin", "mesh advertise deleted: id=%d", id)
		jsonResponse(w, map[string]interface{}{"ok": true})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// --- static routes / static domain suffixes (local policy, not gossiped) ---

// apiMeshRouteSwitch handles GET/PUT /api/mesh/route-switch: the master
// switch for this node's own prefix + domain routes. Turning it off keeps
// every entry (and its per-entry enabled state) but stops advertising both
// lists, so it is the bulk alternative to toggling rows one by one.
func (s *AdminServer) apiMeshRouteSwitch(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		meshCfg, _ := db.GetMeshConfig()
		disabled := false
		if meshCfg != nil {
			disabled = meshCfg.RoutesDisabled
		}
		jsonResponse(w, map[string]interface{}{"disabled": disabled})

	case http.MethodPut:
		var req struct {
			Disabled *bool `json:"disabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.Disabled == nil {
			httpError(w, "disabled required", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		meshCfg, _ := db.GetMeshConfig()
		if meshCfg == nil {
			s.mu.Unlock()
			httpError(w, "mesh config not found", http.StatusNotFound)
			return
		}
		meshCfg.RoutesDisabled = *req.Disabled
		if err := db.PutMeshConfig(meshCfg); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if mesh.GlobalMeshManager != nil {
			mesh.GlobalMeshManager.UpdateConfig(meshCfg.ActiveDomainSuffixes(), meshCfg.ActiveAdvertise())
		}
		s.mu.Unlock()

		util.LogModuleInfo("admin", "mesh route switch: disabled=%v", *req.Disabled)
		jsonResponse(w, map[string]interface{}{"ok": true, "disabled": *req.Disabled})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func ensureStaticRouteIDs(cfg *config.MeshConfig) bool {
	if cfg == nil {
		return false
	}
	var maxID uint64
	for _, r := range cfg.StaticRoutes {
		if r.ID > maxID {
			maxID = r.ID
		}
	}
	for _, r := range cfg.StaticDomainSuffixes {
		if r.ID > maxID {
			maxID = r.ID
		}
	}
	changed := false
	for i := range cfg.StaticRoutes {
		if cfg.StaticRoutes[i].ID == 0 {
			maxID++
			cfg.StaticRoutes[i].ID = maxID
			changed = true
		}
	}
	for i := range cfg.StaticDomainSuffixes {
		if cfg.StaticDomainSuffixes[i].ID == 0 {
			maxID++
			cfg.StaticDomainSuffixes[i].ID = maxID
			changed = true
		}
	}
	return changed
}

func nextStaticRouteID(cfg *config.MeshConfig) uint64 {
	var max uint64
	for _, r := range cfg.StaticRoutes {
		if r.ID > max {
			max = r.ID
		}
	}
	for _, r := range cfg.StaticDomainSuffixes {
		if r.ID > max {
			max = r.ID
		}
	}
	return max + 1
}

func saveStaticRouteConfig(cfg *config.MeshConfig) error {
	if err := db.PutMeshConfig(cfg); err != nil {
		return err
	}
	if mesh.GlobalMeshManager != nil {
		mesh.GlobalMeshManager.SetStaticRoutes(cfg.StaticRoutes, cfg.StaticDomainSuffixes)
	}
	return nil
}

func cleanNodeIDs(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool)
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// apiMeshStaticRoutes handles GET/POST /api/mesh/static-routes.
func (s *AdminServer) apiMeshStaticRoutes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg, _ := db.GetMeshConfig()
		if cfg == nil {
			jsonResponse(w, []interface{}{})
			return
		}
		if ensureStaticRouteIDs(cfg) {
			s.mu.Lock()
			_ = saveStaticRouteConfig(cfg)
			s.mu.Unlock()
		}
		out := make([]map[string]interface{}, 0, len(cfg.StaticRoutes))
		for _, rt := range cfg.StaticRoutes {
			out = append(out, map[string]interface{}{"id": rt.ID, "prefix": rt.Prefix, "node-ids": rt.NodeIDs, "enabled": !rt.Disabled})
		}
		jsonResponse(w, out)

	case http.MethodPost:
		var req struct {
			Prefix  string   `json:"prefix"`
			NodeIDs []string `json:"node-ids"`
			Enabled *bool    `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		if _, _, err := net.ParseCIDR(req.Prefix); err != nil {
			httpError(w, "invalid prefix: "+req.Prefix, http.StatusBadRequest)
			return
		}
		nodes := cleanNodeIDs(req.NodeIDs)
		if len(nodes) == 0 {
			httpError(w, "node-ids required", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		cfg, _ := db.GetMeshConfig()
		if cfg == nil {
			s.mu.Unlock()
			httpError(w, "mesh config not found", http.StatusNotFound)
			return
		}
		ensureStaticRouteIDs(cfg)
		id := nextStaticRouteID(cfg)
		disabled := req.Enabled != nil && !*req.Enabled
		cfg.StaticRoutes = append(cfg.StaticRoutes, config.MeshStaticRoute{ID: id, Prefix: req.Prefix, NodeIDs: nodes, Disabled: disabled})
		if err := saveStaticRouteConfig(cfg); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		util.LogModuleInfo("admin", "mesh static route added: id=%d prefix=%s nodes=%v", id, req.Prefix, nodes)
		jsonResponse(w, map[string]interface{}{"ok": true, "id": id})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiMeshStaticRouteItem handles PUT/DELETE /api/mesh/static-routes/:id.
func (s *AdminServer) apiMeshStaticRouteItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(strings.TrimPrefix(r.URL.Path, "/api/mesh/static-routes/"), 10, 64)
	if err != nil {
		httpError(w, "invalid id", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		var req struct {
			Prefix  string   `json:"prefix"`
			NodeIDs []string `json:"node-ids"`
			Enabled *bool    `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.Prefix == "" && req.NodeIDs == nil && req.Enabled == nil {
			httpError(w, "prefix, node-ids or enabled required", http.StatusBadRequest)
			return
		}
		if req.Prefix != "" {
			if _, _, err := net.ParseCIDR(req.Prefix); err != nil {
				httpError(w, "invalid prefix: "+req.Prefix, http.StatusBadRequest)
				return
			}
		}
		var nodes []string
		if req.NodeIDs != nil {
			nodes = cleanNodeIDs(req.NodeIDs)
			if len(nodes) == 0 {
				httpError(w, "node-ids required", http.StatusBadRequest)
				return
			}
		}
		s.mu.Lock()
		cfg, _ := db.GetMeshConfig()
		if cfg == nil {
			s.mu.Unlock()
			httpError(w, "mesh config not found", http.StatusNotFound)
			return
		}
		ensureStaticRouteIDs(cfg)
		idx := -1
		for i := range cfg.StaticRoutes {
			if cfg.StaticRoutes[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			s.mu.Unlock()
			httpError(w, "id not found", http.StatusNotFound)
			return
		}
		if req.Prefix != "" {
			cfg.StaticRoutes[idx].Prefix = req.Prefix
		}
		if req.NodeIDs != nil {
			cfg.StaticRoutes[idx].NodeIDs = nodes
		}
		if req.Enabled != nil {
			cfg.StaticRoutes[idx].Disabled = !*req.Enabled
		}
		if err := saveStaticRouteConfig(cfg); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		jsonResponse(w, map[string]interface{}{"ok": true})
	case http.MethodDelete:
		s.mu.Lock()
		cfg, _ := db.GetMeshConfig()
		if cfg == nil {
			s.mu.Unlock()
			httpError(w, "mesh config not found", http.StatusNotFound)
			return
		}
		ensureStaticRouteIDs(cfg)
		idx := -1
		for i := range cfg.StaticRoutes {
			if cfg.StaticRoutes[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			s.mu.Unlock()
			httpError(w, "id not found", http.StatusNotFound)
			return
		}
		cfg.StaticRoutes = append(cfg.StaticRoutes[:idx], cfg.StaticRoutes[idx+1:]...)
		if err := saveStaticRouteConfig(cfg); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		jsonResponse(w, map[string]interface{}{"ok": true})
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiMeshStaticDomainSuffixes handles GET/POST /api/mesh/static-domain-suffixes.
func (s *AdminServer) apiMeshStaticDomainSuffixes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg, _ := db.GetMeshConfig()
		if cfg == nil {
			jsonResponse(w, []interface{}{})
			return
		}
		if ensureStaticRouteIDs(cfg) {
			s.mu.Lock()
			_ = saveStaticRouteConfig(cfg)
			s.mu.Unlock()
		}
		out := make([]map[string]interface{}, 0, len(cfg.StaticDomainSuffixes))
		for _, rt := range cfg.StaticDomainSuffixes {
			out = append(out, map[string]interface{}{"id": rt.ID, "suffix": rt.Suffix, "node-ids": rt.NodeIDs, "enabled": !rt.Disabled})
		}
		jsonResponse(w, out)
	case http.MethodPost:
		var req struct {
			Suffix  string   `json:"suffix"`
			NodeIDs []string `json:"node-ids"`
			Enabled *bool    `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(req.Suffix) == "" {
			httpError(w, "suffix required", http.StatusBadRequest)
			return
		}
		nodes := cleanNodeIDs(req.NodeIDs)
		if len(nodes) == 0 {
			httpError(w, "node-ids required", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		cfg, _ := db.GetMeshConfig()
		if cfg == nil {
			s.mu.Unlock()
			httpError(w, "mesh config not found", http.StatusNotFound)
			return
		}
		ensureStaticRouteIDs(cfg)
		id := nextStaticRouteID(cfg)
		disabled := req.Enabled != nil && !*req.Enabled
		cfg.StaticDomainSuffixes = append(cfg.StaticDomainSuffixes, config.MeshStaticDomainSuffix{ID: id, Suffix: req.Suffix, NodeIDs: nodes, Disabled: disabled})
		if err := saveStaticRouteConfig(cfg); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		util.LogModuleInfo("admin", "mesh static domain suffix added: id=%d suffix=%s nodes=%v", id, req.Suffix, nodes)
		jsonResponse(w, map[string]interface{}{"ok": true, "id": id})
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// apiMeshStaticDomainSuffixItem handles PUT/DELETE /api/mesh/static-domain-suffixes/:id.
func (s *AdminServer) apiMeshStaticDomainSuffixItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(strings.TrimPrefix(r.URL.Path, "/api/mesh/static-domain-suffixes/"), 10, 64)
	if err != nil {
		httpError(w, "invalid id", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		var req struct {
			Suffix  string   `json:"suffix"`
			NodeIDs []string `json:"node-ids"`
			Enabled *bool    `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail: "+err.Error(), http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(req.Suffix) == "" && req.NodeIDs == nil && req.Enabled == nil {
			httpError(w, "suffix, node-ids or enabled required", http.StatusBadRequest)
			return
		}
		var nodes []string
		if req.NodeIDs != nil {
			nodes = cleanNodeIDs(req.NodeIDs)
			if len(nodes) == 0 {
				httpError(w, "node-ids required", http.StatusBadRequest)
				return
			}
		}
		s.mu.Lock()
		cfg, _ := db.GetMeshConfig()
		if cfg == nil {
			s.mu.Unlock()
			httpError(w, "mesh config not found", http.StatusNotFound)
			return
		}
		ensureStaticRouteIDs(cfg)
		idx := -1
		for i := range cfg.StaticDomainSuffixes {
			if cfg.StaticDomainSuffixes[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			s.mu.Unlock()
			httpError(w, "id not found", http.StatusNotFound)
			return
		}
		if strings.TrimSpace(req.Suffix) != "" {
			cfg.StaticDomainSuffixes[idx].Suffix = req.Suffix
		}
		if req.NodeIDs != nil {
			cfg.StaticDomainSuffixes[idx].NodeIDs = nodes
		}
		if req.Enabled != nil {
			cfg.StaticDomainSuffixes[idx].Disabled = !*req.Enabled
		}
		if err := saveStaticRouteConfig(cfg); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		jsonResponse(w, map[string]interface{}{"ok": true})
	case http.MethodDelete:
		s.mu.Lock()
		cfg, _ := db.GetMeshConfig()
		if cfg == nil {
			s.mu.Unlock()
			httpError(w, "mesh config not found", http.StatusNotFound)
			return
		}
		ensureStaticRouteIDs(cfg)
		idx := -1
		for i := range cfg.StaticDomainSuffixes {
			if cfg.StaticDomainSuffixes[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			s.mu.Unlock()
			httpError(w, "id not found", http.StatusNotFound)
			return
		}
		cfg.StaticDomainSuffixes = append(cfg.StaticDomainSuffixes[:idx], cfg.StaticDomainSuffixes[idx+1:]...)
		if err := saveStaticRouteConfig(cfg); err != nil {
			s.mu.Unlock()
			httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
			return
		}
		s.mu.Unlock()
		jsonResponse(w, map[string]interface{}{"ok": true})
	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *AdminServer) apiTUN(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		status := map[string]interface{}{
			"available":              tun.Available(),
			"enabled":                true,
			"bypassGateway":          false,
			"bypassGatewaySupported": tun.BypassGatewaySupported(),
			"dhcpEnabled":            false,
			"running":                false,
			"deviceName":             "",
			"routes":                 tun.RouteSnapshot{},
			"logs":                   []string{},
		}
		if s.GetTUNStatus != nil {
			if runtime := s.GetTUNStatus(); runtime != nil {
				for k, v := range runtime {
					status[k] = v
				}
			}
		} else {
			// Fallback: derive from DB config
			tunCfg, _ := db.GetTUNConfig()
			if tunCfg != nil {
				if tunCfg.Enabled != nil {
					status["enabled"] = *tunCfg.Enabled
				}
				status["bypassGateway"] = tunCfg.IsBypassGateway() && tun.BypassGatewaySupported()
				status["dhcpEnabled"] = tunCfg.IsDHCPEnabled()
				if tunCfg.DHCP != nil {
					status["dhcpStaticBindings"] = tunCfg.DHCP.StaticBindings
				}
			}
		}
		jsonResponse(w, status)

	case http.MethodPatch:
		var req struct {
			Enabled            *bool                      `json:"enabled"`
			BypassGateway      *bool                      `json:"bypassGateway"`
			DHCPEnabled        *bool                      `json:"dhcpEnabled"`
			DHCPStaticBindings []config.DHCPStaticBinding `json:"dhcpStaticBindings"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "parse fail", http.StatusBadRequest)
			return
		}

		// TUN enabled toggle — requires callback to start/stop the engine.
		if req.Enabled != nil {
			if s.OnTUNToggle == nil {
				httpError(w, "TUN toggle not available", http.StatusServiceUnavailable)
				return
			}
			if err := s.OnTUNToggle(*req.Enabled); err != nil {
				httpError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			s.mu.Lock()
			tunCfg, _ := db.GetTUNConfig()
			if tunCfg == nil {
				tunCfg = &config.TUNConfig{}
			}
			tunCfg.Enabled = req.Enabled
			if err := db.PutTUNConfig(tunCfg); err != nil {
				s.mu.Unlock()
				httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
				return
			}
			s.mu.Unlock()
			util.LogModuleInfo("admin", "TUN toggle enabled=%v", *req.Enabled)
		}

		// Bypass gateway toggle — config-only, takes effect on next TUN start.
		// Unsupported platforms reject enabling it instead of persisting a
		// setting that would silently do nothing.
		if req.BypassGateway != nil {
			if *req.BypassGateway && !tun.BypassGatewaySupported() {
				httpError(w, fmt.Sprintf("bypass gateway is only supported on Linux (current: %s)", runtime.GOOS), http.StatusBadRequest)
				return
			}
			s.mu.Lock()
			tunCfg, _ := db.GetTUNConfig()
			if tunCfg == nil {
				tunCfg = &config.TUNConfig{}
			}
			tunCfg.BypassGateway = req.BypassGateway
			if err := db.PutTUNConfig(tunCfg); err != nil {
				s.mu.Unlock()
				httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
				return
			}
			s.mu.Unlock()
			util.LogModuleInfo("admin", "TUN bypass-gateway=%v", *req.BypassGateway)
		}

		// DHCP toggle — config-only, takes effect on next TUN start.
		if req.DHCPEnabled != nil {
			s.mu.Lock()
			tunCfg, _ := db.GetTUNConfig()
			if tunCfg == nil {
				tunCfg = &config.TUNConfig{}
			}
			if tunCfg.DHCP == nil {
				tunCfg.DHCP = &config.DHCPConfig{}
			}
			tunCfg.DHCP.Enabled = req.DHCPEnabled
			if err := db.PutTUNConfig(tunCfg); err != nil {
				s.mu.Unlock()
				httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
				return
			}
			s.mu.Unlock()
			util.LogModuleInfo("admin", "TUN dhcp-enabled=%v", *req.DHCPEnabled)
		}

		// DHCP static bindings — update config and hot-reload running server.
		if req.DHCPStaticBindings != nil {
			// Auto-generate ID for bindings without one
			existingIDs := make(map[int]bool)
			for _, b := range req.DHCPStaticBindings {
				if b.ID != "" {
					if id, err := strconv.Atoi(b.ID); err == nil {
						existingIDs[id] = true
					}
				}
			}
			nextID := 1
			for i := range req.DHCPStaticBindings {
				if req.DHCPStaticBindings[i].ID == "" {
					for existingIDs[nextID] {
						nextID++
					}
					req.DHCPStaticBindings[i].ID = strconv.Itoa(nextID)
					existingIDs[nextID] = true
					nextID++
				}
			}
			s.mu.Lock()
			tunCfg, _ := db.GetTUNConfig()
			if tunCfg == nil {
				tunCfg = &config.TUNConfig{}
			}
			if tunCfg.DHCP == nil {
				tunCfg.DHCP = &config.DHCPConfig{}
			}
			tunCfg.DHCP.StaticBindings = req.DHCPStaticBindings
			if err := db.PutTUNConfig(tunCfg); err != nil {
				s.mu.Unlock()
				httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
				return
			}
			s.mu.Unlock()
			if s.OnDHCPStaticBindingsUpdate != nil {
				s.OnDHCPStaticBindingsUpdate(req.DHCPStaticBindings)
			}
			util.LogModuleInfo("admin", "DHCP static-bindings updated (%d entries)", len(req.DHCPStaticBindings))
		}

		jsonResponse(w, map[string]string{"status": "ok"})

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *AdminServer) apiCaptcha(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	cleanupCaptchas()
	pruneLoginAttempts()
	ip := clientIP(r)
	code := randomDigits(captchaDigits)
	storeCaptcha(ip, code)
	png, err := drawCaptcha(code)
	if err != nil {
		httpError(w, "captcha generation failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, private")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(http.StatusOK)
	w.Write(png)
}

func (s *AdminServer) apiLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Captcha  string `json:"captcha"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, "parse fail", http.StatusBadRequest)
		return
	}
	ip := clientIP(r)
	pruneLoginAttempts()
	if wait := loginBlockedFor(ip); wait > 0 {
		secs := int((wait + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error":           "too many attempts",
			"retryAfter":      secs,
			"captchaRequired": captchaRequiredFor(ip),
		})
		return
	}
	needCaptcha := captchaRequiredFor(ip)
	if needCaptcha {
		if req.Captcha == "" || !verifyCaptcha(ip, req.Captcha) {
			writeLoginFailure(w, ip, "invalid captcha", http.StatusUnauthorized)
			return
		}
	}
	if req.Username != s.config.Username || !verifyAdminPassword(s.config.Password, req.Password) {
		writeLoginFailure(w, ip, "invalid credentials", http.StatusUnauthorized)
		return
	}
	clearFailedLogins(ip)
	expires := time.Now().Add(sessionDuration).Unix()
	session := s.signSession(req.Username, expires)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    session,
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
		Expires:  time.Now().Add(sessionDuration),
	})
	jsonResponse(w, map[string]string{"status": "ok"})
}

// writeLoginFailure records the failure, logs it for the console log view and
// reports the backoff (if any) so the client can wait instead of retrying
// blindly.
func writeLoginFailure(w http.ResponseWriter, ip, reason string, status int) {
	count, strikes := recordFailedLogin(ip)
	util.LogModuleWarn("admin", "login failed from %s: %s (failures=%d window, strikes=%d)", ip, reason, count, strikes)
	resp := map[string]interface{}{
		"error":           reason,
		"captchaRequired": captchaRequiredFor(ip),
	}
	if wait := loginBlockedFor(ip); wait > 0 {
		secs := int((wait + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		resp["retryAfter"] = secs
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(resp)
}

func (s *AdminServer) apiLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	jsonResponse(w, map[string]string{"status": "ok"})
}

func (s *AdminServer) apiMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// If auth is disabled (and this is not the forced-auth built-in path),
	// return a default username
	if !s.config.AuthEnabled && !isBuiltinDirect(r) {
		jsonResponse(w, map[string]string{"username": "admin"})
		return
	}

	// Auth is enabled: determine username from authentication method

	// 1. Try mTLS client certificate authentication. VerifiedChains is required
	// for the same reason as authMiddleware: a listener that merely requests a
	// client certificate must not be trusted as having verified it.
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 && len(r.TLS.VerifiedChains) > 0 {
		cn := r.TLS.PeerCertificates[0].Subject.CommonName
		if cn != "" {
			// Return the certificate CN as username
			jsonResponse(w, map[string]string{"username": cn})
			return
		}
	}

	// 2. Try session-based authentication
	username := s.verifySession(r)
	if username != "" {
		jsonResponse(w, map[string]string{"username": username})
		return
	}

	// 3. Other auth methods (signature, token) - return generic admin username
	// If request reached here, it passed authMiddleware, so it's authenticated
	jsonResponse(w, map[string]string{"username": "admin"})
}

func (s *AdminServer) apiAdminAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		AuthEnabled bool   `json:"auth-enabled"`
		Username    string `json:"username"`
		Password    string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, "parse fail", http.StatusBadRequest)
		return
	}

	// If auth is currently enabled, require existing session or API token
	if s.config.AuthEnabled {
		if s.verifySession(r) == "" && !s.verifyAPIToken(r) {
			httpError(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}

	s.mu.Lock()
	s.config.AuthEnabled = req.AuthEnabled
	if req.Username != "" {
		s.config.Username = req.Username
	}
	rotateSecret := false
	if req.Password != "" {
		if hashed, herr := hashAdminPassword(req.Password); herr == nil {
			s.config.Password = hashed
			rotateSecret = true
		} else {
			util.LogModuleWarn("admin", "hash password failed: %v", herr)
		}
	}
	s.mu.Unlock()
	if rotateSecret {
		if err := s.rotateSessionSecret(); err != nil {
			util.LogModuleWarn("admin", "rotate session secret failed: %v", err)
		}
	}

	// Save to database
	if err := db.PutAdminConfig(s.config); err != nil {
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}

	s.mu.Lock()
	s.mu.Unlock()

	util.LogModuleDebug("admin", "config persisted to database")

	// If enabling auth and credentials were just set, create session immediately
	if req.AuthEnabled && req.Username != "" && req.Password != "" {
		expires := time.Now().Add(sessionDuration).Unix()
		session := s.signSession(req.Username, expires)
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookieName,
			Value:    session,
			Path:     "/",
			HttpOnly: true,
			Secure:   r.TLS != nil,
			SameSite: http.SameSiteLaxMode,
			Expires:  time.Now().Add(sessionDuration),
		})
	}

	util.LogModuleInfo("admin", "auth settings updated")
	jsonResponse(w, map[string]string{"status": "ok"})
}

func (s *AdminServer) apiSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		AuthEnabled    bool                    `json:"auth-enabled"`
		Username       string                  `json:"username"`
		Password       string                  `json:"password"`
		ReverseConfigs []*config.ReverseConfig `json:"reverse-configs"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, "parse fail", http.StatusBadRequest)
		return
	}

	// Update auth settings
	s.mu.Lock()
	rotateSecret := false
	if req.Username != "" {
		s.config.AuthEnabled = req.AuthEnabled
		s.config.Username = req.Username
		if req.Password != "" {
			if hashed, herr := hashAdminPassword(req.Password); herr == nil {
				s.config.Password = hashed
				rotateSecret = true
			} else {
				util.LogModuleWarn("admin", "hash password failed: %v", herr)
			}
		}
	}
	s.mu.Unlock()
	if rotateSecret {
		if err := s.rotateSessionSecret(); err != nil {
			util.LogModuleWarn("admin", "rotate session secret failed: %v", err)
		}
	}

	// Save reverse configs to runtime config (setup wizard always replaces the list)
	if len(req.ReverseConfigs) > 0 {
		existing := s.currentReverseConfigs()
		newNames := make(map[string]bool)
		for _, rc := range req.ReverseConfigs {
			if rc == nil {
				continue
			}
			rc.Enabled = true
			// Names and ReverseIDs must be unique across existing configs and within the new list.
			base := rc.Name
			if base == "" {
				base = "reverse"
			}
			candidate := base
			for i := 1; i < 1000; i++ {
				if !newNames[candidate] && !hasReverseName(existing, candidate) {
					break
				}
				candidate = fmt.Sprintf("%s-%d", base, i)
			}
			rc.Name = candidate
			newNames[candidate] = true
		}
	}

	// Save admin config to database
	if err := db.PutAdminConfig(s.config); err != nil {
		httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Save reverse configs to database
	if len(req.ReverseConfigs) > 0 {
		for _, rc := range req.ReverseConfigs {
			if rc == nil {
				continue
			}
			if err := db.PutReverseConfig(rc); err != nil {
				httpError(w, "save fail: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}
	}

	s.mu.Lock()
	s.mu.Unlock()

	util.LogModuleDebug("admin", "config persisted to database")

	// Create session if auth enabled
	if req.AuthEnabled && req.Username != "" {
		expires := time.Now().Add(sessionDuration).Unix()
		session := s.signSession(req.Username, expires)
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookieName,
			Value:    session,
			Path:     "/",
			HttpOnly: true,
			Secure:   r.TLS != nil,
			SameSite: http.SameSiteLaxMode,
			Expires:  time.Now().Add(sessionDuration),
		})
	}

	// Trigger reload
	util.LogModuleInfo("admin", "setup wizard completed")
	jsonResponse(w, map[string]string{"status": "ok"})
}

// ========== Helpers ==========

func (s *AdminServer) render(w http.ResponseWriter, r *http.Request, pageName string, data interface{}) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	// Ensure every page has a non-empty Version for static-file cache busting.
	// Use GetCurrentVersion (git describe format) for consistency across all pages.
	if m, ok := data.(map[string]interface{}); ok {
		// Prefix the browser tab title with the mesh node-id so operators
		// managing multiple nodes can tell tabs apart at a glance.
		if mc, err := db.GetMeshConfig(); err == nil && mc != nil && mc.NodeID != "" {
			m["NodeID"] = mc.NodeID
		}
		// 内建直通（ServeConn）入口的页面跳其它节点时直接走 .phn 域名，
		// 不套本节点反代；普通 OS/LAN 访问才用反代嵌入。
		m["BuiltinDirect"] = isBuiltinDirect(r)
		if v, _ := m["Version"].(string); v == "" {
			if s.GetCurrentVersion != nil {
				if version := s.GetCurrentVersion(); version != "" {
					m["Version"] = version
				} else {
					m["Version"] = adminVersion
				}
			} else {
				m["Version"] = adminVersion
			}
		}
		// Exact version vector this render is based on. SSR pages compare it
		// with SSE updates so a change is not lost when the topic had no
		// version at render time (an absent topic means version 0).
		if util.DefaultVersionNotifier != nil {
			if b, err := json.Marshal(util.DefaultVersionNotifier.Versions()); err == nil {
				m["PageVersions"] = template.JS(b)
			}
		}
	}

	var t *template.Template
	switch pageName {
	case "dashboard.html":
		t = s.pages.dashboard
	case "tun.html":
		t = s.pages.tun
	case "mesh.html":
		t = s.pages.mesh
	case "logs.html":
		t = s.pages.logs
	case "connections.html":
		t = s.pages.connections
	case "proxies.html":
		t = s.pages.proxies
	case "subscriptions.html":
		t = s.pages.subscriptions
	case "rules.html":
		t = s.pages.rules
	case "mappings.html":
		t = s.pages.mappings
	case "resolvers.html":
		t = s.pages.resolvers
	case "admin.html":
		t = s.pages.admin
	case "reverse-wizard.html":
		t = s.pages.reverseWizard
	case "package.html":
		t = s.pages.packagePage
	case "login.html":
		t = s.pages.login
	case "setup.html":
		t = s.pages.setup
	default:
		util.LogModuleError("admin", "unknown page: %s", pageName)
		http.Error(w, "Not Found", http.StatusNotFound)
		return
	}

	if r.Header.Get("HX-Request") == "true" {
		var buf bytes.Buffer
		if err := t.ExecuteTemplate(&buf, "content", data); err != nil {
			util.LogModuleError("admin", "fragment template error (%s): %v", pageName, err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		writePageBody(w, r, buf.Bytes())
		return
	}

	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		util.LogModuleError("admin", "template error (%s): %v", pageName, err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	writePageBody(w, r, buf.Bytes())
}

// writePageBody writes a rendered HTML page, gzip-compressing it when the
// client accepts it. Console pages are server-rendered and /mesh reaches tens
// of KB, so compression materially shortens refreshes over mesh links.
func writePageBody(w http.ResponseWriter, r *http.Request, body []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Vary", "Accept-Encoding")
	if len(body) >= staticGzipMin && acceptsGzip(r) {
		if z, err := gzipBytes(body); err == nil {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(len(z)))
			w.Write(z)
			return
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Write(body)
}

func jsonResponse(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

// p2pRuntimeByProxy returns the live P2P snapshot keyed by proxy name. The
// proxies list carries configuration and runtime in one response, so the
// console never stitches two independently fetched views together.
func p2pRuntimeByProxy() map[string]map[string]interface{} {
	out := make(map[string]map[string]interface{})
	if p2p.GlobalP2PManager == nil {
		return out
	}
	peers := p2p.GlobalP2PManager.GetPeers()
	for i := range peers {
		peer := &peers[i]
		if peer.ProxyName == "" {
			continue
		}
		out[peer.ProxyName] = map[string]interface{}{
			"status":      peer.Status,
			"lastError":   peer.LastError,
			"transport":   peer.Transport,
			"legPhase":    peer.LegPhase,
			"legDrops":    peer.LegDrops,
			"legOversize": peer.LegOversize,
			"nodeId":      peer.NodeID,
		}
	}
	return out
}

// proxySummaryWithRuntime attaches the live P2P snapshot (nil when no peer is
// running for that proxy) to a proxy summary.
func proxySummaryWithRuntime(p *config.Proxy, rt map[string]map[string]interface{}) map[string]interface{} {
	m := proxySummary(p)
	if m == nil {
		return nil
	}
	if r, ok := rt[p.Name]; ok {
		m["runtime"] = r
	} else {
		m["runtime"] = nil
	}
	return m
}

// proxySummary returns a safe-to-serialize summary of a Proxy (no circular Next refs).
func proxySummary(p *config.Proxy) map[string]interface{} {
	if p == nil {
		return nil
	}
	return map[string]interface{}{
		"name":    p.Name,
		"enabled": p.IsEnabled(),
		"type":    p.Type,
		"server":  p.Server,
		"port":    p.Port,
		"sni":     p.Sni,
		"udp":     p.IsUDP(),
		"p2p":     p.IsP2P(),
		// Raw configured values only. "Effective" (p2p && p2p-udp, p2p && v2)
		// is derived by the console so the sub-options stay visible while the
		// parent switch is off and there is a single source of truth.
		"p2p-udp":                p.IsP2PUDPSet(),
		"p2p-identity-optional":  p.IsP2PIdentityOptional(),
		"v2":                     p.V2,
		"path-mtu":               p.PathMTUValue(),
		"carrier":                dialer.HTCarrierLabel(p),
		"via":                    p.ViaProxy,
		"skip-cert-verify":       p.SkipCertVerify,
		"password":               p.Password,
		"url":                    p.URL,
		"username":               p.Username,
		"flow":                   p.Flow,
		"reverse-address":        p.ReverseAddress,
		"private-key":            p.PrivateKey,
		"private-key-passphrase": p.PrivateKeyPassphrase,
		"health-check-url":       p.HealthCheckURL,
	}
}

// mappingSummary returns a safe-to-serialize summary of a Mapping.
func mappingSummary(m *config.Mapping) map[string]interface{} {
	if m == nil {
		return nil
	}
	return map[string]interface{}{
		"name":                  m.Name,
		"enabled":               m.IsEnabled(),
		"type":                  m.Type,
		"port":                  m.Port,
		"reverseAddress":        m.ReverseAddress,
		"dstHost":               m.DstHost,
		"dstPort":               m.DstPort,
		"sni":                   m.Sni,
		"password":              m.Password,
		"p2p-identity-optional": m.IsP2PIdentityOptional(),
	}
}

func httpError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

// generateSelfSignedCert generates a self-signed TLS certificate and key.
// Returns PEM-encoded certificate and key.
func generateSelfSignedCert() (certPEM, keyPEM []byte, err error) {
	// Generate private key
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, fmt.Errorf("generate key fail: %w", err)
	}

	// Create certificate template
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			Organization: []string{"Phaethon"},
			CommonName:   "Phaethon Admin",
		},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost", "*.phn"},
	}

	// Create certificate
	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, fmt.Errorf("create certificate fail: %w", err)
	}

	// Encode to PEM
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)})

	return certPEM, keyPEM, nil
}

// loadOrGenerateTLSCert loads TLS cert/key from database or generates and saves them.
func (s *AdminServer) loadOrGenerateTLSCert() (certPEM, keyPEM []byte, err error) {
	// Try to load existing cert and key from database
	certData, certErr := db.GetTLSCertificate()
	keyData, keyErr := db.GetTLSKey()
	if certErr == nil && keyErr == nil && len(certData) > 0 && len(keyData) > 0 {
		util.LogModuleInfo("admin", "loaded TLS cert from database")
		return certData, keyData, nil
	}

	// Generate new cert and key
	certPEM, keyPEM, err = generateSelfSignedCert()
	if err != nil {
		return nil, nil, err
	}

	// Save to database
	if err := db.PutTLSCertificate(certPEM); err != nil {
		util.LogModuleWarn("admin", "failed to save TLS cert to database: %v", err)
	} else {
		util.LogModuleInfo("admin", "saved TLS cert to database")
	}
	if err := db.PutTLSKey(keyPEM); err != nil {
		util.LogModuleWarn("admin", "failed to save TLS key to database: %v", err)
	} else {
		util.LogModuleInfo("admin", "saved TLS key to database")
	}

	return certPEM, keyPEM, nil
}

// apiLogModules handles GET/PUT /api/log/modules.
// GET: returns all module log levels and the global level.
// PUT: sets module log levels. Body: {"modules": {"socks5": "debug", "trojan": "warn"}}
//
//	or {"global": "debug"} to set the global level.
func (s *AdminServer) apiLogModules(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		modules := util.ListModuleLogLevels()
		result := make(map[string]string, len(modules))
		for k, v := range modules {
			result[k] = util.LogLevelString(v)
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"global":  util.LogLevelString(util.GlobalLogLevel()),
			"modules": result,
		})

	case http.MethodPut:
		var req struct {
			Global  string            `json:"global"`
			Modules map[string]string `json:"modules"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
			return
		}
		if req.Global != "" {
			if level, ok := util.ParseLogLevel(req.Global); ok {
				util.SetLogLevel(level)
			} else {
				http.Error(w, `{"error":"invalid global level"}`, http.StatusBadRequest)
				return
			}
		}
		applied := make(map[string]string)
		for module, levelStr := range req.Modules {
			if level, ok := util.ParseLogLevel(levelStr); ok {
				util.SetModuleLogLevel(module, level)
				applied[module] = levelStr
			}
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"global":  util.LogLevelString(util.GlobalLogLevel()),
			"applied": applied,
		})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
