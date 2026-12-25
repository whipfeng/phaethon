package config

import "testing"

func TestParseSubscriptionWithDNSProxyServerNameserver(t *testing.T) {
	content := `
dns:
  enable: true
  proxy-server-nameserver: ['https://doh.example/dns-query/abc']
  default-nameserver: [223.5.5.5, 119.29.29.29]
  nameserver: [114.114.114.114]
proxies:
  - {name: n1, type: anytls, server: node.example.com, port: 443, password: pw, sni: a.example.com}
`
	proxies, dns, err := ParseSubscriptionWithDNS(content)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(proxies) != 1 || proxies[0].Server != "node.example.com" {
		t.Fatalf("unexpected proxies: %+v", proxies)
	}
	if dns == nil {
		t.Fatal("expected dns section")
	}
	ns := dns.ProxyServerNameservers()
	if len(ns) != 1 || ns[0] != "https://doh.example/dns-query/abc" {
		t.Fatalf("unexpected proxy-server nameservers: %v", ns)
	}
	if len(dns.DefaultNameserver) != 2 {
		t.Fatalf("unexpected bootstrap nameservers: %v", dns.DefaultNameserver)
	}
}

func TestParseSubscriptionWithDNSFallsBackToNameserver(t *testing.T) {
	content := `
dns:
  nameserver: [223.5.5.5]
proxies:
  - {name: n1, type: anytls, server: node.example.com, port: 443, password: pw}
`
	_, dns, err := ParseSubscriptionWithDNS(content)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ns := dns.ProxyServerNameservers()
	if len(ns) != 1 || ns[0] != "223.5.5.5" {
		t.Fatalf("expected nameserver fallback, got %v", ns)
	}
}

func TestParseSubscriptionWithoutDNS(t *testing.T) {
	content := "anytls://pw@node.example.com:443?sni=a.example.com#n1"
	proxies, dns, err := ParseSubscriptionWithDNS(content)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if dns != nil {
		t.Fatalf("expected nil dns for URI subscription, got %+v", dns)
	}
	if len(proxies) != 1 {
		t.Fatalf("unexpected proxies: %+v", proxies)
	}
}
