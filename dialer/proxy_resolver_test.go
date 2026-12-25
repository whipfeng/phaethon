package dialer

import (
	"context"
	"encoding/base64"
	"fmt"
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
