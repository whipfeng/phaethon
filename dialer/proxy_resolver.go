package dialer

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"phaethon/util"
)

// ProxyResolver resolves proxy-server hostnames through the DNS servers a
// subscription declares in its `dns.proxy-server-nameserver` field. Providers
// front their nodes with domain records that public/OS resolvers may answer
// with a blocked or sinkholed address; the provider's own resolver returns the
// real addresses (this mirrors Clash's proxy-server-nameserver behavior).
type ProxyResolver struct {
	endpoints []string // DoH URLs (https://) or plain DNS servers (ip[:port])
	bootstrap []string // plain DNS servers used to resolve DoH endpoint hosts

	mu    sync.Mutex
	cache map[string]dnsCacheEntry
}

type dnsCacheEntry struct {
	ips     []string
	expires time.Time
}

var globalProxyResolver atomic.Pointer[ProxyResolver]

const (
	dnsMinTTL = 60 * time.Second
	dnsMaxTTL = 10 * time.Minute
	dnsNegTTL = 15 * time.Second
)

// SetProxyResolver installs the resolver used for proxy-server hostnames.
// Passing nil restores OS/system resolution.
func SetProxyResolver(r *ProxyResolver) {
	globalProxyResolver.Store(r)
}

// HasProxyResolver reports whether a subscription-provided resolver is active.
func HasProxyResolver() bool {
	return globalProxyResolver.Load() != nil
}

// ConfigureProxyResolver merges endpoints and bootstrap servers into the active
// resolver. Empty input leaves the current resolver untouched; when every
// endpoint is empty the resolver is cleared (system resolution).
func ConfigureProxyResolver(endpoints, bootstrap []string) {
	endpoints = dedupeStrings(endpoints)
	bootstrap = dedupeStrings(bootstrap)
	if len(endpoints) == 0 {
		return
	}
	cur := globalProxyResolver.Load()
	if cur != nil {
		endpoints = dedupeStrings(append(append([]string{}, cur.endpoints...), endpoints...))
		bootstrap = dedupeStrings(append(append([]string{}, cur.bootstrap...), bootstrap...))
	}
	SetProxyResolver(newProxyResolver(endpoints, bootstrap))
	util.LogModuleInfo("resolver", "proxy-server nameservers: %s", strings.Join(endpoints, ","))
}

func newProxyResolver(endpoints, bootstrap []string) *ProxyResolver {
	return &ProxyResolver{
		endpoints: endpoints,
		bootstrap: bootstrap,
		cache:     make(map[string]dnsCacheEntry),
	}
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
// IP literals pass through, a configured resolver is preferred, and OS
// resolution is used as a last resort so behavior never regresses.
func ResolveProxyServer(ctx context.Context, host string) ([]string, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []string{host}, nil
	}
	if r := globalProxyResolver.Load(); r != nil {
		ips, err := r.LookupHost(ctx, host)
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
	if ips, ok := r.cacheGet(host); ok {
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
	r.cachePut(host, nil, dnsNegTTL)
	return nil, lastErr
}

func (r *ProxyResolver) cacheGet(host string) ([]string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.cache[host]
	if !ok || time.Now().After(e.expires) {
		return nil, false
	}
	if len(e.ips) == 0 {
		return nil, false
	}
	return append([]string{}, e.ips...), true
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

func (r *ProxyResolver) queryEndpoint(ctx context.Context, ep, host string) ([]string, time.Duration, error) {
	if strings.HasPrefix(ep, "http://") || strings.HasPrefix(ep, "https://") {
		return r.queryDoH(ctx, ep, host)
	}
	return r.queryUDP(ctx, ep, host)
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

	client := &http.Client{
		Timeout:   8 * time.Second,
		Transport: &http.Transport{DialContext: r.dialDoHHost(ctx)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/dns-message")
	resp, err := client.Do(req)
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

// dialDoHHost dials the DoH endpoint. Endpoint hostnames are resolved through
// the bootstrap servers (plain DNS) to avoid depending on the very resolver we
// are trying to reach.
func (r *ProxyResolver) dialDoHHost(parent context.Context) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		if net.ParseIP(host) != nil {
			return DialRouteAwareContext(ctx, network, address)
		}
		ips, err := r.bootstrapLookup(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("bootstrap %s: %w", host, err)
		}
		var firstErr error
		for _, ip := range ips {
			conn, err := DialRouteAwareContext(ctx, network, net.JoinHostPort(ip, port))
			if err == nil {
				return conn, nil
			}
			if firstErr == nil {
				firstErr = err
			}
		}
		if firstErr == nil {
			firstErr = fmt.Errorf("no address for %s", host)
		}
		return nil, firstErr
	}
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

// dialProxyServerContext dials a proxy server through the subscription resolver
// (when configured) and returns the first reachable address.
func dialProxyServerContext(ctx context.Context, host string, port int) (net.Conn, error) {
	ips, err := ResolveProxyServer(ctx, host)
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
