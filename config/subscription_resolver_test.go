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
