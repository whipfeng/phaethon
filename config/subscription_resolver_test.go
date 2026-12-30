package config

import (
	"context"
	"testing"
)

type stubResolver struct{}

func (stubResolver) LookupHost(context.Context, string) ([]string, error) {
	return []string{"127.0.0.1"}, nil
}

func TestSetNodesAttachesSubscriptionResolver(t *testing.T) {
	r := stubResolver{}
	sub := &Subscription{Name: "s1", Resolver: r}
	sub.SetNodes([]*Proxy{{Name: "n1", Server: "node.example.test", Port: 443}})
	p := sub.SubProxies["n1"]
	if p == nil {
		t.Fatal("node missing from pool")
	}
	if p.ServerResolver != r {
		t.Fatalf("expected subscription resolver on node, got %#v", p.ServerResolver)
	}
}

func TestSetNodesWithoutResolverLeavesSystemDNS(t *testing.T) {
	sub := &Subscription{Name: "s2"}
	sub.SetNodes([]*Proxy{{Name: "n1", Server: "node.example.test", Port: 443}})
	if sub.SubProxies["n1"].ServerResolver != nil {
		t.Fatal("expected nil resolver")
	}
}

func TestSubscriptionsKeepDistinctResolvers(t *testing.T) {
	r1 := &stubResolver{}
	r2 := &stubResolver{}
	s1 := &Subscription{Name: "s1", Resolver: r1}
	s2 := &Subscription{Name: "s2", Resolver: r2}
	s1.SetNodes([]*Proxy{{Name: "node", Server: "a.example.test", Port: 443}})
	s2.SetNodes([]*Proxy{{Name: "node", Server: "b.example.test", Port: 443}})
	if s1.SubProxies["node"].ServerResolver != r1 {
		t.Fatalf("s1 node got wrong resolver: %#v", s1.SubProxies["node"].ServerResolver)
	}
	if s2.SubProxies["node"].ServerResolver != r2 {
		t.Fatalf("s2 node got wrong resolver: %#v", s2.SubProxies["node"].ServerResolver)
	}
}
