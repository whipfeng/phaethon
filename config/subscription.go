package config

import (
	"crypto/md5"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// FetchSubscription downloads subscription content from URL using the system
// trust store. If dialFunc is provided, HTTP requests will go through the proxy.
func FetchSubscription(subURL string, dialFunc func(network, addr string) (net.Conn, error)) (string, error) {
	return FetchSubscriptionWithRoots(subURL, dialFunc, nil)
}

// DefaultSubscriptionUA is sent when a subscription does not set user-agent.
// Many providers vary the response by UA; older Clash UAs can return a reduced
// or empty node list, so default to a modern client's UA.
const DefaultSubscriptionUA = "v2rayN/6.31"

// FetchSubscriptionWithRoots downloads subscription content trusting rootCAs in
// addition to the system pool. Subscription endpoints are often mesh nodes whose
// certificates are issued by the mesh CA and therefore not in the OS trust store.
// A nil rootCAs keeps the default system-only behavior.
func FetchSubscriptionWithRoots(subURL string, dialFunc func(network, addr string) (net.Conn, error), rootCAs *x509.CertPool) (string, error) {
	return FetchSubscriptionWithUA(subURL, "", dialFunc, rootCAs)
}

// FetchSubscriptionWithUA is FetchSubscriptionWithRoots with a configurable
// User-Agent. An empty userAgent selects DefaultSubscriptionUA.
func FetchSubscriptionWithUA(subURL, userAgent string, dialFunc func(network, addr string) (net.Conn, error), rootCAs *x509.CertPool) (string, error) {
	transport := &http.Transport{Dial: dialFunc}
	if rootCAs != nil {
		transport.TLSClientConfig = &tls.Config{RootCAs: rootCAs}
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: transport}
	req, err := http.NewRequest("GET", subURL, nil)
	if err != nil {
		return "", err
	}
	if userAgent == "" {
		userAgent = DefaultSubscriptionUA
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "*/*")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return "", fmt.Errorf("subscription: HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// ClashDNS is the subset of Clash's `dns:` section that affects how proxy
// server hostnames are resolved. Providers often point their node domains at
// decoy/sinkholed addresses for public resolvers and expect clients to use
// proxy-server-nameserver to find the real ones.
type ClashDNS struct {
	Enable                *bool    `yaml:"enable,omitempty"`
	ProxyServerNameserver []string `yaml:"proxy-server-nameserver,omitempty"`
	DefaultNameserver     []string `yaml:"default-nameserver,omitempty"`
	Nameserver            []string `yaml:"nameserver,omitempty"`
}

// ProxyServerNameservers returns the nameservers that must be used for proxy
// server hostnames, preferring proxy-server-nameserver and falling back to the
// generic nameserver list.
func (d *ClashDNS) ProxyServerNameservers() []string {
	if d == nil {
		return nil
	}
	if len(d.ProxyServerNameserver) > 0 {
		return d.ProxyServerNameserver
	}
	return d.Nameserver
}

// ParseSubscription parses subscription content into Proxy list.
// Supports:
//   - Base64-encoded URI list (most common)
//   - Plain URI list (one per line)
//   - Clash YAML format
func ParseSubscription(content string) ([]*Proxy, error) {
	proxies, _, err := ParseSubscriptionWithDNS(content)
	return proxies, err
}

// ParseSubscriptionWithDNS is ParseSubscription plus the Clash `dns:` section
// when the content is Clash YAML (nil for URI subscriptions).
func ParseSubscriptionWithDNS(content string) ([]*Proxy, *ClashDNS, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, nil, nil
	}

	// Try base64 decode first
	decoded := content
	if d, err := tryBase64Decode(content); err == nil {
		decoded = d
	}

	var proxies []*Proxy
	var dns *ClashDNS
	var err error

	// Try Clash YAML format
	if strings.Contains(decoded, "proxies:") {
		proxies, dns, err = parseClashSubscriptionFull(decoded)
		if err != nil {
			// Fallback to URI list if YAML parse fails
			proxies, err = parseURIList(decoded)
			dns = nil
		}
	} else {
		proxies, err = parseURIList(decoded)
	}
	if err != nil {
		return nil, nil, err
	}

	// Post-process: normalize VLESS UUIDs and fill missing SNI/skipVerify
	normalizeVLESSUUIDs(proxies)
	fillVLESSMissingSNI(proxies)
	normalizeVLESSWS(proxies)
	proxies = filterPseudoProxies(proxies)
	return proxies, dns, nil
}

// normalizeVLESSUUIDs converts non-standard UUIDs (like subscription tokens)
// to standard 32-hex UUIDs that xray-core accepts.
func normalizeVLESSUUIDs(proxies []*Proxy) {
	for _, p := range proxies {
		if p.Type != ProxyVLESS {
			continue
		}
		p.UUID = parseUUID(p.UUID)
	}
}

// parseUUID converts any string to a valid UUID.
// If already a standard UUID, returns as-is.
// Otherwise uses MD5 hash to derive a 16-byte UUID.
func parseUUID(s string) string {
	if s == "" {
		return s
	}
	// Remove common separators
	clean := strings.ReplaceAll(s, "-", "")
	clean = strings.ReplaceAll(clean, " ", "")

	// Check if it's already a valid hex UUID (32 or 36 chars with dashes)
	if len(clean) == 32 {
		if _, err := hex.DecodeString(clean); err == nil {
			return s // already valid
		}
	}

	// Try base64 decode (some UUIDs are base64-encoded 16 bytes)
	if decoded, err := base64.StdEncoding.DecodeString(s); err == nil && len(decoded) == 16 {
		return hex.EncodeToString(decoded)
	}
	if decoded, err := base64.URLEncoding.DecodeString(s); err == nil && len(decoded) == 16 {
		return hex.EncodeToString(decoded)
	}

	// Fallback: derive UUID from MD5 hash of the string
	hash := md5.Sum([]byte(s))
	return hex.EncodeToString(hash[:])
}

func fillVLESSMissingSNI(proxies []*Proxy) {
	// First: copy servername to sni for VLESS nodes if sni is empty
	for _, p := range proxies {
		if p.Type == ProxyVLESS && p.Sni == "" && p.Servername != "" {
			p.Sni = p.Servername
		}
	}

	serverInfo := make(map[string]struct {
		sni        string
		skipVerify bool
	})
	for _, p := range proxies {
		if p.Type == ProxyVLESS {
			continue
		}
		key := fmt.Sprintf("%s:%d", p.Server, p.Port)
		if p.Sni != "" {
			info := serverInfo[key]
			info.sni = p.Sni
			info.skipVerify = info.skipVerify || p.SkipCertVerify
			serverInfo[key] = info
		}
	}
	serverOnlyInfo := make(map[string]struct {
		sni        string
		skipVerify bool
	})
	for _, p := range proxies {
		if p.Type == ProxyVLESS {
			continue
		}
		if p.Sni != "" {
			info := serverOnlyInfo[p.Server]
			if info.sni == "" {
				info.sni = p.Sni
			}
			info.skipVerify = info.skipVerify || p.SkipCertVerify
			serverOnlyInfo[p.Server] = info
		}
	}
	for _, p := range proxies {
		if p.Type != ProxyVLESS {
			continue
		}
		if p.Sni != "" {
			continue
		}
		key := fmt.Sprintf("%s:%d", p.Server, p.Port)
		if info, ok := serverInfo[key]; ok && info.sni != "" {
			p.Sni = info.sni
			if info.skipVerify {
				p.SkipCertVerify = true
			}
			continue
		}
		if info, ok := serverOnlyInfo[p.Server]; ok && info.sni != "" {
			p.Sni = info.sni
			if info.skipVerify {
				p.SkipCertVerify = true
			}
		}
	}
}

func tryBase64Decode(s string) (string, error) {
	// Pad if needed
	padding := len(s) % 4
	if padding > 0 {
		s += strings.Repeat("=", 4-padding)
	}
	decoded, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}

func parseURIList(content string) ([]*Proxy, error) {
	var proxies []*Proxy
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		p, err := parseURI(line)
		if err != nil {
			continue // skip invalid lines
		}
		if p != nil {
			proxies = append(proxies, p)
		}
	}
	return proxies, nil
}

func parseURI(uri string) (*Proxy, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, err
	}

	name := u.Fragment
	if name == "" {
		name = u.Host
	}
	// URL decode name
	if decoded, err := url.QueryUnescape(name); err == nil {
		name = decoded
	}

	host := u.Hostname()
	port, _ := strconv.Atoi(u.Port())

	switch u.Scheme {
	case "ss":
		return parseSSURI(u, name, host, port)
	case "trojan":
		return parseTrojanURI(u, name, host, port)
	case "hysteria", "hysteria2", "hy2":
		return parseHysteria2URI(u, name, host, port)
	case "http", "https":
		return parseHTTPURI(u, name, host, port)
	case "socks5":
		return parseSocks5URI(u, name, host, port)
	case "vless":
		return parseVLESSURI(u, name, host, port)
	case "anytls":
		return parseAnyTLSURI(u, name, host, port)
	default:
		return nil, fmt.Errorf("unsupported scheme: %s", u.Scheme)
	}
}

// ss://BASE64(method:password)@server:port#name
// ss://BASE64(method:password@server:port)#name
func parseSSURI(u *url.URL, name, host string, port int) (*Proxy, error) {
	var method, password string

	if u.User != nil {
		// ss://BASE64(method:password)@server:port#name
		encoded := u.User.Username()
		decoded, err := tryBase64Decode(encoded)
		if err != nil {
			return nil, err
		}
		parts := strings.SplitN(decoded, ":", 2)
		if len(parts) == 2 {
			method = parts[0]
			password = parts[1]
		}
	} else {
		// ss://BASE64(method:password@server:port)#name
		encoded := strings.TrimPrefix(u.String(), "ss://")
		if idx := strings.Index(encoded, "#"); idx != -1 {
			encoded = encoded[:idx]
		}
		decoded, err := tryBase64Decode(encoded)
		if err != nil {
			return nil, err
		}
		// decoded: method:password@server:port
		atIdx := strings.LastIndex(decoded, "@")
		if atIdx == -1 {
			return nil, fmt.Errorf("invalid ss uri")
		}
		mp := decoded[:atIdx]
		hp := decoded[atIdx+1:]
		parts := strings.SplitN(mp, ":", 2)
		if len(parts) == 2 {
			method = parts[0]
			password = parts[1]
		}
		hostPort := strings.SplitN(hp, ":", 2)
		if len(hostPort) == 2 {
			host = hostPort[0]
			port, _ = strconv.Atoi(hostPort[1])
		}
	}

	return &Proxy{
		Name:     name,
		Type:     "ss", // ss maps to shadowsocks
		Server:   host,
		Port:     port,
		Password: password,
		Cipher:   method,
	}, nil
}

// trojan://password@server:port?sni=xxx&allowInsecure=1#name
func parseTrojanURI(u *url.URL, name, host string, port int) (*Proxy, error) {
	password := u.User.Username()

	q := u.Query()
	p := &Proxy{
		Name:     name,
		Type:     ProxyTROJAN,
		Server:   host,
		Port:     port,
		Password: password,
		Sni:      q.Get("sni"),
	}
	if q.Get("allowInsecure") == "1" || q.Get("skip-cert-verify") == "true" {
		p.SkipCertVerify = true
	}
	if q.Get("udp") == "true" || q.Get("udp") == "1" {
		t := true
		p.UDP = &t
	}
	return p, nil
}

// hysteria2://password@server:port?sni=xxx&insecure=1#name
func parseHysteria2URI(u *url.URL, name, host string, port int) (*Proxy, error) {
	password := u.User.Username()

	q := u.Query()
	p := &Proxy{
		Name:     name,
		Type:     ProxyHYSTERIA2,
		Server:   host,
		Port:     port,
		Password: password,
		Sni:      q.Get("sni"),
	}
	if q.Get("insecure") == "1" || q.Get("insecure") == "true" || q.Get("skip-cert-verify") == "true" {
		p.SkipCertVerify = true
	}
	p.PinSHA256 = q.Get("pinSHA256")
	if p.PinSHA256 == "" {
		p.PinSHA256 = q.Get("pin-sha256")
	}
	if q.Get("udp") == "true" || q.Get("udp") == "1" {
		t := true
		p.UDP = &t
	}
	return p, nil
}

// http://username:password@server:port#name
func parseHTTPURI(u *url.URL, name, host string, port int) (*Proxy, error) {
	p := &Proxy{
		Name:   name,
		Type:   ProxyHTTP,
		Server: host,
		Port:   port,
	}
	if u.User != nil {
		p.Username = u.User.Username()
		p.Password, _ = u.User.Password()
	}
	return p, nil
}

// socks5://username:password@server:port#name
func parseSocks5URI(u *url.URL, name, host string, port int) (*Proxy, error) {
	p := &Proxy{
		Name:   name,
		Type:   ProxySOCKS5,
		Server: host,
		Port:   port,
	}
	if u.User != nil {
		p.Username = u.User.Username()
		p.Password, _ = u.User.Password()
	}
	return p, nil
}

// vless://uuid@server:port?encryption=none&sni=xxx&...#name
func parseVLESSURI(u *url.URL, name, host string, port int) (*Proxy, error) {
	uuid := u.User.Username()

	q := u.Query()
	p := &Proxy{
		Name:     name,
		Type:     ProxyVLESS,
		Server:   host,
		Port:     port,
		Password: uuid,
		UUID:     uuid,
		Sni:      q.Get("sni"),
	}
	// Always parse skip-cert-verify regardless of security type
	if q.Get("allowInsecure") == "1" || q.Get("skip-cert-verify") == "true" || q.Get("insecure") == "1" {
		p.SkipCertVerify = true
	}
	if q.Get("flow") != "" {
		p.Flow = q.Get("flow")
	}
	p.Cipher = q.Get("security") // borrow Cipher field to store security type for logging
	p.Transport = q.Get("type")
	p.WSPath = q.Get("path")
	p.WSHost = q.Get("host")
	p.Fingerprint = q.Get("fp")
	p.Sni = q.Get("sni")
	if p.Sni == "" {
		p.Sni = q.Get("servername")
	}
	if strings.EqualFold(p.Cipher, "reality") {
		opts := map[string]string{}
		if pbk := q.Get("pbk"); pbk != "" {
			opts["public-key"] = pbk
		}
		if sid := q.Get("sid"); sid != "" {
			opts["short-id"] = sid
		}
		if len(opts) > 0 {
			p.RealityOpts = opts
		}
	}
	return p, nil
}

// anytls://password@server:port?sni=example.com&insecure=1#name
func parseAnyTLSURI(u *url.URL, name, host string, port int) (*Proxy, error) {
	q := u.Query()
	password := ""
	if u.User != nil {
		// The AnyTLS password is the whole userinfo (the reference client hashes
		// User.String()), so a value containing ':' must not be split.
		password = u.User.String()
	}
	p := &Proxy{
		Name:     name,
		Type:     ProxyANYTLS,
		Server:   host,
		Port:     port,
		Password: password,
		Sni:      q.Get("sni"),
	}
	if p.Sni == "" {
		p.Sni = q.Get("servername")
	}
	if q.Get("insecure") == "1" || q.Get("insecure") == "true" || q.Get("allowInsecure") == "1" || q.Get("skip-cert-verify") == "true" {
		p.SkipCertVerify = true
	}
	p.Fingerprint = q.Get("fp")
	return p, nil
}

// filterPseudoProxies drops provider information nodes ("remaining traffic",
// "plan expires", ...) that are not real proxies.
func filterPseudoProxies(proxies []*Proxy) []*Proxy {
	out := proxies[:0]
	for _, p := range proxies {
		if p == nil {
			continue
		}
		if isPseudoNodeName(p.Name) {
			continue
		}
		out = append(out, p)
	}
	return out
}

func isPseudoNodeName(name string) bool {
	for _, kw := range []string{"剩余流量", "剩余", "到期", "重置", "套餐", "官网", "客服", "下次", "流量"} {
		if strings.Contains(name, kw) {
			return true
		}
	}
	return false
}

// normalizeVLESSWS fills flat WS fields from Clash's nested ws-opts so the
// dialer does not depend on the YAML shape.
func normalizeVLESSWS(proxies []*Proxy) {
	for _, p := range proxies {
		if p == nil {
			continue
		}
		if p.WSOpts != nil {
			if p.WSPath == "" {
				p.WSPath = p.WSOpts.Path
			}
			if p.WSHost == "" {
				if h, ok := p.WSOpts.Headers["Host"]; ok {
					p.WSHost = h
				} else if h, ok := p.WSOpts.Headers["host"]; ok {
					p.WSHost = h
				}
			}
		}
		if p.Transport == "" && p.WSPath != "" {
			p.Transport = "ws"
		}
	}
}

// parseClashSubscription parses Clash YAML subscription format
func parseClashSubscription(content string) ([]*Proxy, error) {
	proxies, _, err := parseClashSubscriptionFull(content)
	return proxies, err
}

// parseClashSubscriptionFull parses Clash YAML including the `dns:` section.
func parseClashSubscriptionFull(content string) ([]*Proxy, *ClashDNS, error) {
	type clashSub struct {
		Proxies []*Proxy  `yaml:"proxies"`
		DNS     *ClashDNS `yaml:"dns"`
	}
	var sub clashSub
	if err := yaml.Unmarshal([]byte(content), &sub); err != nil {
		return nil, nil, err
	}
	return sub.Proxies, sub.DNS, nil
}
