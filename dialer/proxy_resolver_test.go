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
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"phaethon/config"
)

func dnsAnswer(query []byte, ips ...string) ([]byte, error) {
	var p dnsmessage.Parser
	hdr, err := p.Start(query)
	if err != nil {
		return nil, fmt.Errorf("parse query: %w", err)
	}
	qs, err := p.AllQuestions()
	if err != nil || len(qs) == 0 {
		return nil, fmt.Errorf("parse questions: %w", err)
	}
	msg := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: hdr.ID, Response: true, Authoritative: true},
		Questions: qs,
	}
	for _, s := range ips {
		ip := net.ParseIP(s).To4()
		if ip == nil {
			return nil, fmt.Errorf("not an IPv4: %s", s)
		}
		var a [4]byte
		copy(a[:], ip)
		msg.Answers = append(msg.Answers, dnsmessage.Resource{
			Header: dnsmessage.ResourceHeader{
				Name:  qs[0].Name,
				Type:  dnsmessage.TypeA,
				Class: dnsmessage.ClassINET,
				TTL:   300,
			},
			Body: &dnsmessage.AResource{A: a},
		})
	}
	return msg.Pack()
}

func mustAnswer(t *testing.T, query []byte, ips ...string) []byte {
	t.Helper()
	out, err := dnsAnswer(query, ips...)
	if err != nil {
		t.Fatalf("build answer: %v", err)
	}
	return out
}

func TestProxyResolverLookupViaDoHAndCache(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		raw, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if err != nil {
			http.Error(w, "bad dns param", http.StatusBadRequest)
			return
		}
		answer, err := dnsAnswer(raw, "203.0.113.7")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(answer)
	}))
	defer srv.Close()

	r := NewProxyResolver([]string{srv.URL + "/dns-query"}, nil)
	ips, err := r.LookupHost(context.Background(), "node.example.test")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if len(ips) != 1 || ips[0] != "203.0.113.7" {
		t.Fatalf("unexpected ips: %v", ips)
	}
	if _, err := r.LookupHost(context.Background(), "node.example.test"); err != nil {
		t.Fatalf("cached lookup: %v", err)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("expected 1 DoH request (cache hit), got %d", got)
	}
}

func TestProxyResolverInstancesDoNotShareCache(t *testing.T) {
	newDoH := func(ip string, hits *int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(hits, 1)
			raw, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
			if err != nil {
				http.Error(w, "bad dns param", http.StatusBadRequest)
				return
			}
			answer, err := dnsAnswer(raw, ip)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/dns-message")
			_, _ = w.Write(answer)
		}))
	}
	var hitsA, hitsB int32
	srvA := newDoH("203.0.113.10", &hitsA)
	defer srvA.Close()
	srvB := newDoH("203.0.113.20", &hitsB)
	defer srvB.Close()

	rA := NewProxyResolver([]string{srvA.URL + "/dns-query"}, nil)
	rB := NewProxyResolver([]string{srvB.URL + "/dns-query"}, nil)
	ipsA, err := rA.LookupHost(context.Background(), "same-name.example.test")
	if err != nil {
		t.Fatalf("lookup A: %v", err)
	}
	ipsB, err := rB.LookupHost(context.Background(), "same-name.example.test")
	if err != nil {
		t.Fatalf("lookup B: %v", err)
	}
	if len(ipsA) != 1 || ipsA[0] != "203.0.113.10" {
		t.Fatalf("A ips = %v", ipsA)
	}
	if len(ipsB) != 1 || ipsB[0] != "203.0.113.20" {
		t.Fatalf("B ips = %v", ipsB)
	}
	if atomic.LoadInt32(&hitsA) != 1 || atomic.LoadInt32(&hitsB) != 1 {
		t.Fatalf("expected one query per resolver, hits A=%d B=%d", hitsA, hitsB)
	}
}

func TestProxyResolverLookupViaPlainUDP(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, rerr := pc.ReadFrom(buf)
			if rerr != nil {
				return
			}
			answer, aerr := dnsAnswer(buf[:n], "198.51.100.9")
			if aerr != nil {
				return
			}
			_, _ = pc.WriteTo(answer, addr)
		}
	}()

	r := NewProxyResolver([]string{pc.LocalAddr().String()}, nil)
	ips, err := r.LookupHost(context.Background(), "node2.example.test")
	if err != nil {
		t.Fatalf("lookup via udp: %v", err)
	}
	if len(ips) != 1 || ips[0] != "198.51.100.9" {
		t.Fatalf("unexpected ips: %v", ips)
	}
}

func TestDialProxyServerContextUsesResolver(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		conn, aerr := ln.Accept()
		if aerr == nil {
			accepted <- struct{}{}
			conn.Close()
		}
	}()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, derr := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if derr != nil {
			http.Error(w, "bad dns", http.StatusBadRequest)
			return
		}
		answer, aerr := dnsAnswer(raw, "127.0.0.1")
		if aerr != nil {
			http.Error(w, aerr.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(answer)
	}))
	defer srv.Close()

	owner := &config.Proxy{ServerResolver: NewProxyResolver([]string{srv.URL + "/dns-query"}, nil)}

	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialProxyServerContext(ctx, owner.ServerResolver, "only-in-doh.example.test", port)
	if err != nil {
		t.Fatalf("dial via resolver: %v", err)
	}
	conn.Close()
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("listener was not reached through the resolved address")
	}
}

func TestDialHandshakeConnUsesOwnerResolver(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, aerr := ln.Accept()
		if aerr == nil {
			conn.Close()
		}
	}()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, derr := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if derr != nil {
			http.Error(w, "bad dns", http.StatusBadRequest)
			return
		}
		answer, aerr := dnsAnswer(raw, "127.0.0.1")
		if aerr != nil {
			http.Error(w, aerr.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(answer)
	}))
	defer srv.Close()

	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	owner := &config.Proxy{
		Type:           config.ProxyANYTLS,
		Server:         "scoped-only.example.test",
		Port:           port,
		ServerResolver: NewProxyResolver([]string{srv.URL + "/dns-query"}, nil),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, cleanup, err := dialHandshakeConn(ctx, owner)
	if err != nil {
		t.Fatalf("handshake dial: %v", err)
	}
	cleanup()
	conn.Close()
}

func TestResolveProxyServerPassesIPLiteral(t *testing.T) {
	ips, err := ResolveProxyServer(context.Background(), nil, "192.0.2.1")
	if err != nil {
		t.Fatalf("resolve ip: %v", err)
	}
	if len(ips) != 1 || ips[0] != "192.0.2.1" {
		t.Fatalf("unexpected ips: %v", ips)
	}
}

func TestParseDNSResponseCollectsA(t *testing.T) {
	query, err := buildAQuery("x.example.test", 1)
	if err != nil {
		t.Fatalf("build query: %v", err)
	}
	ips, ttl, err := parseDNSResponse(mustAnswer(t, query, "203.0.113.11", "203.0.113.12"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(ips) != 2 || ips[0] != "203.0.113.11" || ips[1] != "203.0.113.12" {
		t.Fatalf("unexpected ips: %v", ips)
	}
	if ttl != 300*time.Second {
		t.Fatalf("unexpected ttl: %v", ttl)
	}
}

// TestProxyResolverDoHClientSettings: the shared DoH transport must keep
// HTTP/2 enabled (RFC 8484) despite the custom DialContext.
func TestProxyResolverDoHClientSettings(t *testing.T) {
	r := NewProxyResolver([]string{"https://doh.example/dns-query"}, nil)
	if r.dohClient == nil {
		t.Fatal("dohClient not initialized")
	}
	tr, ok := r.dohClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("unexpected transport %T", r.dohClient.Transport)
	}
	if !tr.ForceAttemptHTTP2 {
		t.Fatal("DoH transport must enable ForceAttemptHTTP2")
	}
}

// TestProxyResolverNegativeCache: a failing lookup is cached briefly so every
// dial attempt does not re-hit the DoH endpoint.
func TestProxyResolverNegativeCache(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	r := NewProxyResolver([]string{srv.URL + "/dns-query"}, nil)
	if _, err := r.LookupHost(context.Background(), "neg.example.test"); err == nil {
		t.Fatal("expected lookup error")
	}
	if _, err := r.LookupHost(context.Background(), "neg.example.test"); err == nil {
		t.Fatal("expected cached negative error")
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("negative cache ineffective: %d DoH hits, want 1", got)
	}
}

// TestProxyResolverLookupViaDoT: tls:// endpoints speak RFC 7858 DNS-over-TLS
// with 2-byte length framing and resolve endpoint hosts via bootstrap.
func TestProxyResolverLookupViaDoT(t *testing.T) {
	certSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	cert := certSrv.TLS.Certificates[0]
	certSrv.Close()

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatalf("tls listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var lb [2]byte
				if _, rerr := io.ReadFull(c, lb[:]); rerr != nil {
					return
				}
				n := int(binary.BigEndian.Uint16(lb[:]))
				query := make([]byte, n)
				if _, rerr := io.ReadFull(c, query); rerr != nil {
					return
				}
				answer, aerr := dnsAnswer(query, "198.51.100.77")
				if aerr != nil {
					return
				}
				out := make([]byte, 2+len(answer))
				binary.BigEndian.PutUint16(out[:2], uint16(len(answer)))
				copy(out[2:], answer)
				_, _ = c.Write(out)
			}(conn)
		}
	}()

	r := NewProxyResolver([]string{"tls://" + ln.Addr().String()}, nil)
	r.tlsConfig = &tls.Config{InsecureSkipVerify: true}
	ips, err := r.LookupHost(context.Background(), "dot.example.test")
	if err != nil {
		t.Fatalf("DoT lookup: %v", err)
	}
	if len(ips) != 1 || ips[0] != "198.51.100.77" {
		t.Fatalf("unexpected DoT ips: %v", ips)
	}
}

// TestProxyResolverUDPURLScheme: udp://host:port endpoints are accepted.
func TestProxyResolverUDPURLScheme(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, rerr := pc.ReadFrom(buf)
			if rerr != nil {
				return
			}
			answer, aerr := dnsAnswer(buf[:n], "198.51.100.88")
			if aerr != nil {
				return
			}
			_, _ = pc.WriteTo(answer, addr)
		}
	}()
	r := NewProxyResolver([]string{"udp://" + pc.LocalAddr().String()}, nil)
	ips, err := r.LookupHost(context.Background(), "udpurl.example.test")
	if err != nil {
		t.Fatalf("udp:// lookup: %v", err)
	}
	if len(ips) != 1 || ips[0] != "198.51.100.88" {
		t.Fatalf("unexpected ips: %v", ips)
	}
}

// TestHTunnelHTTPClientUsesScopedResolver: the direct h_tunnel HTTP client must
// resolve its server through the subscription resolver (not OS DNS).
func TestHTunnelHTTPClientUsesScopedResolver(t *testing.T) {
	doh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, derr := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if derr != nil {
			http.Error(w, "bad dns", http.StatusBadRequest)
			return
		}
		answer, aerr := dnsAnswer(raw, "127.0.0.1")
		if aerr != nil {
			http.Error(w, aerr.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(answer)
	}))
	defer doh.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 1024)
				_, _ = c.Read(buf)
				_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"))
			}(conn)
		}
	}()
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	proxy := &config.Proxy{
		Name:           "HT1",
		Type:           config.ProxyH_TUNNEL,
		Server:         "ht-only-in-doh.example.test",
		Port:           port,
		ServerResolver: NewProxyResolver([]string{doh.URL + "/dns-query"}, nil),
	}
	client := NewHTunnelHTTPClient(proxy)
	resp, err := client.Get("http://" + proxy.Server + ":" + strconv.Itoa(port) + "/")
	if err != nil {
		t.Fatalf("htunnel client get: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}
