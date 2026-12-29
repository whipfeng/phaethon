package mesh

import (
	"net"
	"testing"

	"phaethon/config"
)

// staticRouteFixture registers two peers with subnets so nodeMap resolves
// remote subnets, then merges gossip routes/domains for the dynamic side.
func staticRouteFixture(t *testing.T, dynamicPrefix, dynamicSuffix string) *MeshManager {
	t.Helper()
	m := newTestMeshManagerWithDomains(t, "self", "100.64.1.0/24", nil)
	ms9 := newMockPeerSender("ms9")
	ms10 := newMockPeerSender("ms10")
	m.topology.RegisterPeer(ms9)
	m.topology.RegisterPeer(ms10)
	m.topology.UpdateGossip(ms9, GossipInfo{
		ClaimedSubnets: []GossipClaimedSubnet{{Subnet: "100.64.9.0/24", NodeID: "ms9", Hop: 0}},
	})
	gossip := GossipInfo{
		ClaimedSubnets: []GossipClaimedSubnet{{Subnet: "100.64.10.0/24", NodeID: "ms10", Hop: 0}},
	}
	if dynamicPrefix != "" {
		gossip.Routes = []GossipRoute{{Prefix: dynamicPrefix, NodeID: "ms10"}}
	}
	if dynamicSuffix != "" {
		gossip.DomainSuffixes = []GossipDomainSuffix{{Suffix: dynamicSuffix, NodeID: "ms10"}}
	}
	m.topology.UpdateGossip(ms10, gossip)
	return m
}

func findRoute(t *testing.T, m *MeshManager, prefix string) *MeshRoute {
	t.Helper()
	for _, r := range m.RouteTableRoutes() {
		if r.Prefix.String() == prefix {
			rr := r
			return &rr
		}
	}
	return nil
}

func TestStaticPrefixRouteWinsOverDynamicAndCanBeDisabled(t *testing.T) {
	m := staticRouteFixture(t, "192.0.2.0/24", "")
	m.SetStaticRoutes([]config.MeshStaticRoute{
		{ID: 1, Prefix: "192.0.2.0/24", NodeIDs: []string{"ms9"}},
	}, nil)
	m.recomputeRoutes()

	route := findRoute(t, m, "192.0.2.0/24")
	if route == nil {
		t.Fatal("static prefix route missing from route table")
	}
	if got := m.SelectEgressNodeID(net.ParseIP("203.0.113.10"), "192.0.2.0/24", route.Entries); got != "ms9" {
		t.Fatalf("static route selected %q, want ms9 (static must win over dynamic ms10)", got)
	}

	// Park it: static entry disappears, dynamic owner takes over.
	m.SetStaticRoutes([]config.MeshStaticRoute{
		{ID: 1, Prefix: "192.0.2.0/24", NodeIDs: []string{"ms9"}, Disabled: true},
	}, nil)
	m.recomputeRoutes()
	route = findRoute(t, m, "192.0.2.0/24")
	if route == nil {
		t.Fatal("dynamic route vanished when static entry was disabled")
	}
	for _, e := range route.Entries {
		if e.Source == RouteSourceStatic {
			t.Fatalf("disabled static entry still applied: %+v", route.Entries)
		}
	}
	if got := m.SelectEgressNodeID(net.ParseIP("203.0.113.10"), "192.0.2.0/24", route.Entries); got != "ms10" {
		t.Fatalf("after disabling static route selected %q, want dynamic ms10", got)
	}
}

func TestStaticDomainRouteWinsAndCanBeDisabled(t *testing.T) {
	m := staticRouteFixture(t, "", "googlevideo.com")
	m.SetStaticRoutes(nil, []config.MeshStaticDomainSuffix{
		{ID: 2, Suffix: "googlevideo.com", NodeIDs: []string{"ms9"}},
	})
	m.recomputeRoutes()

	src := net.ParseIP("203.0.113.20")
	subnet, _ := m.ResolveDomainSubnet(src, "rr1---sn.googlevideo.com")
	if subnet == nil || subnet.String() != "100.64.9.0/24" {
		t.Fatalf("static domain route resolved to %v, want ms9 subnet 100.64.9.0/24", subnet)
	}

	// Park it: resolution falls back to the dynamic owner (ms10).
	m.SetStaticRoutes(nil, []config.MeshStaticDomainSuffix{
		{ID: 2, Suffix: "googlevideo.com", NodeIDs: []string{"ms9"}, Disabled: true},
	})
	m.recomputeRoutes()
	subnet, _ = m.ResolveDomainSubnet(src, "rr1---sn.googlevideo.com")
	if subnet == nil || subnet.String() != "100.64.10.0/24" {
		t.Fatalf("disabled static domain route resolved to %v, want dynamic ms10 subnet 100.64.10.0/24", subnet)
	}
}

func TestDisabledStaticRoutesIgnoredByMatchers(t *testing.T) {
	tun := &IPIPTunnel{}
	routes := []config.MeshStaticRoute{
		{ID: 1, Prefix: "192.0.2.0/24", NodeIDs: []string{"ms9"}, Disabled: true},
	}
	if nodes, ok := tun.MatchStaticRoute(net.ParseIP("192.0.2.10"), routes); ok {
		t.Fatalf("disabled static prefix route matched: nodes=%v", nodes)
	}
	suffixes := []config.MeshStaticDomainSuffix{
		{ID: 2, Suffix: "googlevideo.com", NodeIDs: []string{"ms9"}, Disabled: true},
	}
	if nodes, ok := tun.MatchStaticDomainSuffix("rr1---sn.googlevideo.com", suffixes); ok {
		t.Fatalf("disabled static domain route matched: nodes=%v", nodes)
	}
}
