package dialer

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"phaethon/config"
	"phaethon/util"
)

// ProxyResolver resolves proxy-server hostnames through the DNS servers a
// subscription declares in its `dns.proxy-server-nameserver` field. Providers
// front their nodes with domain records that public/OS resolvers may answer
// with a blocked or sinkholed address; the provider's own resolver returns the
// real addresses (this mirrors Clash's proxy-server-nameserver behavior).
type ProxyResolver struct {
	endpoints []string // DoH URLs (https://), DoT (tls://) or plain DNS servers (ip[:port])
	bootstrap []string // plain DNS servers used to resolve DoH/DoT endpoint hosts

	// dohClient is shared across lookups so HTTP/2 connections are pooled
	// instead of leaking one Transport per query. DialContext resolves the
	// endpoint host through bootstrap servers.
	dohClient *http.Client
	// tlsConfig overrides the DoT client TLS config (tests); nil verifies the
	// endpoint certificate normally.
	tlsConfig *tls.Config

	mu    sync.Mutex
	cache map[string]dnsCacheEntry
}

type dnsCacheEntry struct {
	ips     []string
	err     error
	expires time.Time
}

const (
	dnsMinTTL = 60 * time.Second
	dnsMaxTTL = 10 * time.Minute
	dnsNegTTL = 15 * time.Second
)

// NewProxyResolver builds the provider-scoped resolver for one subscription.
// Endpoints are DoH URLs (https://) or plain DNS servers (ip[:port]); bootstrap
// servers resolve DoH endpoint hosts. It returns nil when nothing is configured.
func NewProxyResolver(endpoints, bootstrap []string) *ProxyResolver {
	endpoints = dedupeStrings(endpoints)
	if len(endpoints) == 0 {
		return nil
	}
	bootstrap = dedupeStrings(bootstrap)
	util.LogModuleInfo("resolver", "proxy-server nameservers: %s", strings.Join(endpoints, ","))
	r := &ProxyResolver{
		endpoints: endpoints,
		bootstrap: bootstrap,
		cache:     make(map[string]dnsCacheEntry),
	}
	r.dohClient = &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			// Go disables HTTP/2 when a custom DialContext is set unless
			// ForceAttemptHTTP2 is on; RFC 8484 requires HTTP/2 for DoH.
			ForceAttemptHTTP2:   true,
			DialContext:         r.dialDoHHost,
			TLSHandshakeTimeout: 5 * time.Second,
			IdleConnTimeout:     60 * time.Second,
			MaxIdleConnsPerHost: 2,
		},
	}
	return r
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// ResolveProxyServer returns the addresses to dial for a proxy-server host.
// IP literals pass through, the owning subscription's resolver is preferred,
// and OS resolution is used as a last resort so behavior never regresses.
func ResolveProxyServer(ctx context.Context, resolver config.ProxyResolver, host string) ([]string, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []string{host}, nil
	}
	if resolver != nil {
		ips, err := resolver.LookupHost(ctx, host)
		if err == nil && len(ips) > 0 {
			return ips, nil
		}
		util.LogModuleWarn("resolver", "proxy-server lookup %s via subscription dns failed: %v; falling back to system", host, err)
	}
	return ResolveRouteAware(host)
}

// LookupHost performs A lookups against the configured endpoints in order.
func (r *ProxyResolver) LookupHost(ctx context.Context, host string) ([]string, error) {
	if r == nil {
		return nil, fmt.Errorf("nil resolver")
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if ips, err, ok := r.cacheGet(host); ok {
		if err != nil {
			return nil, err
		}
		return ips, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var lastErr error
	for _, ep := range r.endpoints {
		ips, ttl, err := r.queryEndpoint(ctx, ep, host)
		if err != nil {
			lastErr = err
			continue
		}
		if len(ips) > 0 {
			r.cachePut(host, ips, ttl)
			return ips, nil
		}
		lastErr = fmt.Errorf("%s: no A records for %s", ep, host)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no nameservers configured")
	}
	r.cachePutErr(host, lastErr, dnsNegTTL)
	return nil, lastErr
}

func (r *ProxyResolver) cacheGet(host string) ([]string, error, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.cache[host]
	if !ok || time.Now().After(e.expires) {
		return nil, nil, false
	}
	return append([]string{}, e.ips...), e.err, true
}

func (r *ProxyResolver) cachePut(host string, ips []string, ttl time.Duration) {
	if ttl < dnsMinTTL && len(ips) > 0 {
		ttl = dnsMinTTL
	}
	if ttl > dnsMaxTTL {
		ttl = dnsMaxTTL
	}
	r.mu.Lock()
	r.cache[host] = dnsCacheEntry{ips: append([]string{}, ips...), expires: time.Now().Add(ttl)}
	r.mu.Unlock()
}

// cachePutErr stores a short negative entry so a failing resolver is not hit
// on every dial attempt (negative DNS caching).
func (r *ProxyResolver) cachePutErr(host string, err error, ttl time.Duration) {
	if ttl <= 0 {
		ttl = dnsNegTTL
	}
	r.mu.Lock()
	r.cache[host] = dnsCacheEntry{err: err, expires: time.Now().Add(ttl)}
	r.mu.Unlock()
}

func (r *ProxyResolver) queryEndpoint(ctx context.Context, ep, host string) ([]string, time.Duration, error) {
	switch {
	case strings.HasPrefix(ep, "https://") || strings.HasPrefix(ep, "http://"):
		return r.queryDoH(ctx, ep, host)
	case strings.HasPrefix(ep, "tls://"):
		return r.queryDoT(ctx, ep, host)
	case strings.HasPrefix(ep, "udp://"):
		return r.queryUDP(ctx, strings.TrimPrefix(ep, "udp://"), host)
	default:
		return r.queryUDP(ctx, ep, host)
	}
}

func buildAQuery(host string, id uint16) ([]byte, error) {
	name, err := dnsmessage.NewName(host + ".")
	if err != nil {
		return nil, fmt.Errorf("bad name %q: %w", host, err)
	}
	msg := dnsmessage.Message{
		Header: dnsmessage.Header{ID: id, RecursionDesired: true},
		Questions: []dnsmessage.Question{{
			Name:  name,
			Type:  dnsmessage.TypeA,
			Class: dnsmessage.ClassINET,
		}},
	}
	return msg.Pack()
}

func parseDNSResponse(raw []byte) ([]string, time.Duration, error) {
	var p dnsmessage.Parser
	hdr, err := p.Start(raw)
	if err != nil {
		return nil, 0, err
	}
	if hdr.RCode != dnsmessage.RCodeSuccess {
		return nil, 0, fmt.Errorf("dns rcode %s", hdr.RCode)
	}
	if _, err := p.AllQuestions(); err != nil {
		return nil, 0, err
	}
	var ips []string
	minTTL := uint32(0)
	for {
		ah, err := p.AnswerHeader()
		if err == dnsmessage.ErrSectionDone {
			break
		}
		if err != nil {
			return nil, 0, err
		}
		switch ah.Type {
		case dnsmessage.TypeA:
			res, err := p.AResource()
			if err != nil {
				return nil, 0, err
			}
			ips = append(ips, net.IP(res.A[:]).String())
			if minTTL == 0 || ah.TTL < minTTL {
				minTTL = ah.TTL
			}
		default:
			if err := p.SkipAnswer(); err != nil {
				return nil, 0, err
			}
		}
	}
	return ips, time.Duration(minTTL) * time.Second, nil
}

func (r *ProxyResolver) queryDoH(ctx context.Context, endpoint, host string) ([]string, time.Duration, error) {
	raw, err := buildAQuery(host, 0)
	if err != nil {
		return nil, 0, err
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, 0, fmt.Errorf("bad doh url %q: %w", endpoint, err)
	}
	q := u.Query()
	q.Set("dns", base64.RawURLEncoding.EncodeToString(raw))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/dns-message")
	resp, err := r.dohClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, 0, fmt.Errorf("doh %s: HTTP %d", u.Host, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, 0, err
	}
	return parseDNSResponse(body)
}

func (r *ProxyResolver) queryUDP(ctx context.Context, server, host string) ([]string, time.Duration, error) {
	addr := server
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(server, "53")
	}
	id := uint16(time.Now().UnixNano())
	raw, err := buildAQuery(host, id)
	if err != nil {
		return nil, 0, err
	}
	conn, err := DialRouteAwareContext(ctx, "udp", addr)
	if err != nil {
		return nil, 0, err
	}
	defer conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	if _, err := conn.Write(raw); err != nil {
		return nil, 0, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, 0, err
	}
	resp := buf[:n]
	if len(resp) < 2 || uint16(resp[0])<<8|uint16(resp[1]) != id {
		return nil, 0, fmt.Errorf("dns reply id mismatch")
	}
	return parseDNSResponse(resp)
}

// dialDoHHost dials a DoH endpoint. Endpoint hostnames are resolved through
// the bootstrap servers (plain DNS) to avoid depending on the very resolver we
// are trying to reach.
func (r *ProxyResolver) dialDoHHost(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	return r.dialEndpoint(ctx, network, host, port)
}

// dialEndpoint connects to host:port, resolving host through the bootstrap
// servers when it is not an IP literal.
func (r *ProxyResolver) dialEndpoint(ctx context.Context, network, host, port string) (net.Conn, error) {
	if net.ParseIP(host) != nil {
		return DialRouteAwareContext(ctx, network, net.JoinHostPort(host, port))
	}
	ips, err := r.bootstrapLookup(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("bootstrap %s: %w", host, err)
	}
	var firstErr error
	for _, ip := range ips {
		conn, derr := DialRouteAwareContext(ctx, network, net.JoinHostPort(ip, port))
		if derr == nil {
			return conn, nil
		}
		if firstErr == nil {
			firstErr = derr
		}
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("no address for %s", host)
	}
	return nil, firstErr
}

// queryDoT resolves host over DNS-over-TLS (RFC 7858): DNS message framed by
// a 2-byte big-endian length prefix inside a TLS connection to port 853.
func (r *ProxyResolver) queryDoT(ctx context.Context, endpoint, host string) ([]string, time.Duration, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, 0, fmt.Errorf("bad dot url %q: %w", endpoint, err)
	}
	hostPort := u.Host
	if hostPort == "" {
		return nil, 0, fmt.Errorf("bad dot url %q: missing host", endpoint)
	}
	h, p, err := net.SplitHostPort(hostPort)
	if err != nil {
		h = strings.Trim(hostPort, "[]")
		p = "853"
	}
	raw, err := buildAQuery(host, 0)
	if err != nil {
		return nil, 0, err
	}
	base, err := r.dialEndpoint(ctx, "tcp", h, p)
	if err != nil {
		return nil, 0, err
	}
	cfg := r.tlsConfig
	if cfg == nil {
		cfg = &tls.Config{ServerName: h, MinVersion: tls.VersionTLS12}
	} else if cfg.ServerName == "" {
		c := cfg.Clone()
		c.ServerName = h
		cfg = c
	}
	tlsConn := tls.Client(base, cfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		base.Close()
		return nil, 0, fmt.Errorf("dot handshake %s: %w", h, err)
	}
	defer tlsConn.Close()
	deadline := time.Now().Add(5 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = tlsConn.SetDeadline(deadline)
	msg := make([]byte, 2+len(raw))
	binary.BigEndian.PutUint16(msg[:2], uint16(len(raw)))
	copy(msg[2:], raw)
	if _, err := tlsConn.Write(msg); err != nil {
		return nil, 0, err
	}
	var lenBuf [2]byte
	if _, err := io.ReadFull(tlsConn, lenBuf[:]); err != nil {
		return nil, 0, err
	}
	n := int(binary.BigEndian.Uint16(lenBuf[:]))
	if n <= 0 || n > 64*1024 {
		return nil, 0, fmt.Errorf("dot %s: bad response length %d", h, n)
	}
	resp := make([]byte, n)
	if _, err := io.ReadFull(tlsConn, resp); err != nil {
		return nil, 0, err
	}
	return parseDNSResponse(resp)
}

func (r *ProxyResolver) bootstrapLookup(ctx context.Context, host string) ([]string, error) {
	var lastErr error
	for _, srv := range r.bootstrap {
		ips, _, err := r.queryUDP(ctx, srv, host)
		if err == nil && len(ips) > 0 {
			return ips, nil
		}
		lastErr = err
	}
	// Bootstrap DNS is only used for the DoH endpoint itself; OS resolution is
	// an acceptable fallback there.
	if ips, err := ResolveRouteAware(host); err == nil && len(ips) > 0 {
		return ips, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no bootstrap nameservers")
	}
	return nil, lastErr
}

// firstIP returns the first IPv4 address in ips, falling back to any address.
func firstIP(ips []string) net.IP {
	for _, s := range ips {
		if ip := net.ParseIP(s); ip != nil {
			if ip4 := ip.To4(); ip4 != nil {
				return ip4
			}
		}
	}
	for _, s := range ips {
		if ip := net.ParseIP(s); ip != nil {
			return ip
		}
	}
	return nil
}

// dialProxyServerContext dials a proxy server through its subscription resolver
// (when configured) and returns the first reachable address.
func dialProxyServerContext(ctx context.Context, resolver config.ProxyResolver, host string, port int) (net.Conn, error) {
	ips, err := ResolveProxyServer(ctx, resolver, host)
	if err != nil {
		return nil, err
	}
	var firstErr error
	for _, ip := range ips {
		conn, derr := DialRouteAwareContext(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
		if derr == nil {
			util.SetTCPNoDelay(conn)
			return conn, nil
		}
		if firstErr == nil {
			firstErr = derr
		}
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("no usable address for %s", host)
	}
	return nil, firstErr
}
