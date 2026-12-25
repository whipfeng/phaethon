package config

import "testing"

func TestEnsureSubscriptionResolverUsesFactoryOnce(t *testing.T) {
	var seen *ClashDNS
	calls := 0
	SetSubscriptionResolverFactory(func(d *ClashDNS) ProxyResolver {
		calls++
		seen = d
		return stubResolver{}
	})
	defer SetSubscriptionResolverFactory(nil)

	dns := &ClashDNS{ProxyServerNameserver: []string{"https://doh.example/dns-query/x"}}
	sub := &Subscription{Name: "s", DNS: dns}
	EnsureSubscriptionResolver(sub)
	if sub.Resolver == nil {
		t.Fatal("expected resolver")
	}
	if seen != dns || calls != 1 {
		t.Fatalf("factory calls=%d seen=%p", calls, seen)
	}
	first := sub.Resolver
	EnsureSubscriptionResolver(sub)
	if sub.Resolver != first || calls != 1 {
		t.Fatal("resolver should be built only once")
	}
}

func TestEnsureSubscriptionResolverSkipsWithoutDNS(t *testing.T) {
	SetSubscriptionResolverFactory(func(*ClashDNS) ProxyResolver { return stubResolver{} })
	defer SetSubscriptionResolverFactory(nil)
	sub := &Subscription{Name: "s"}
	EnsureSubscriptionResolver(sub)
	if sub.Resolver != nil {
		t.Fatal("expected nil resolver without dns section")
	}
}

func TestAttachResolverToNodes(t *testing.T) {
	r := stubResolver{}
	nodes := map[string]*Proxy{"a": {Name: "a"}, "b": {Name: "b"}}
	AttachResolverToNodes(nodes, r)
	for name, p := range nodes {
		if p.ServerResolver != r {
			t.Fatalf("%s: resolver not attached", name)
		}
	}
}
