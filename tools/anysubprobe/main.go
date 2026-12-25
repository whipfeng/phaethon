package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"phaethon/config"
	"phaethon/dialer"
)

func main() {
	url := strings.TrimSpace(os.Args[1])
	content, err := config.FetchSubscriptionWithUA(url, "clash-verge/v2.6.0", nil, nil)
	if err != nil {
		fmt.Println("fetch fail:", err)
		os.Exit(1)
	}
	proxies, dns, err := config.ParseSubscriptionWithDNS(content)
	if err != nil {
		fmt.Println("parse fail:", err)
		os.Exit(1)
	}
	var resolver config.ProxyResolver
	if ns := dns.ProxyServerNameservers(); len(ns) > 0 {
		resolver = dialer.NewProxyResolver(ns, dns.DefaultNameserver)
		fmt.Printf("resolver endpoints=%v bootstrap=%v\n", ns, dns.DefaultNameserver)
		for _, p := range proxies {
			p.ServerResolver = resolver
		}
	} else {
		fmt.Println("no dns section in subscription")
	}
	var target *config.Proxy
	for _, p := range proxies {
		if strings.EqualFold(p.Type, config.ProxyANYTLS) {
			target = p
			break
		}
	}
	if target == nil {
		fmt.Println("no anytls node")
		os.Exit(1)
	}
	fmt.Printf("node=%s server=%s:%d sni=%s\n", target.Name, target.Server, target.Port, target.Sni)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	conn, err := dialer.ChainDialContext(ctx, target, "www.gstatic.com", 204)
	if err != nil {
		fmt.Println("FAIL:", err)
		os.Exit(1)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(conn, "HEAD /generate_204 HTTP/1.1\r\nHost: www.gstatic.com\r\nConnection: close\r\n\r\n")
	buf := make([]byte, 128)
	n, _ := conn.Read(buf)
	fmt.Printf("OK %s %q\n", time.Since(start).Round(time.Millisecond), string(buf[:n]))
}
