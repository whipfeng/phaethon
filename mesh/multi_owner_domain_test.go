package mesh

import (
	"fmt"
	"net"
	"sort"
	"testing"
)

func newTestMeshManagerWithDomains(t *testing.T, nodeID, subnetStr string, domains []string) *MeshManager {
	t.Helper()
	_, subnet, err := net.ParseCIDR(subnetStr)
	if err != nil {
		t.Fatalf("parse subnet %q: %v", subnetStr, err)
	}
	_, meshNet, err := net.ParseCIDR("100.64.0.0/10")
	if err != nil {
		t.Fatal(err)
	}
	return NewMeshManager(nodeID, net.ParseIP("100.64.1.1"), nil, subnet, subnetStr, domains, nil, meshNet, 24)
}

func domainTreeOwners(nodes []map[string]interface{}, full string) []string {
	for _, n := range nodes {
		if n["full"] == full {
			raw, _ := n["owners"].([]string)
			return raw
		}
		children, _ := n["children"].([]map[string]interface{})
		if got := domainTreeOwners(children, full); got != nil {
			return got
		}
	}
	return nil
}

// TestMultipleOwnersSameDomainSuffix verifies that two nodes declaring the
// same domain suffix both survive gossip aggregation, the admin tree and the
// relayed gossip summary — matching the multi-owner route behavior.
func TestMultipleOwnersSameDomainSuffix(t *testing.T) {
	m := newTestMeshManagerWithDomains(t, "self", "100.64.1.0/24", nil)

	ms9 := newMockPeerSender("ms9")
	ms10 := newMockPeerSender("ms10")
	m.topology.RegisterPeer(ms9)
	m.topology.RegisterPeer(ms10)
	m.topology.UpdateGossip(ms9, GossipInfo{
		DomainSuffixes: []GossipDomainSuffix{{Suffix: "git.example.com", NodeID: "ms9"}},
		ClaimedSubnets: []GossipClaimedSubnet{
			{Subnet: "100.64.9.0/24", NodeID: "ms9", Hop: 0},
		},
	})
	m.topology.UpdateGossip(ms10, GossipInfo{
		DomainSuffixes: []GossipDomainSuffix{{Suffix: "git.example.com", NodeID: "ms10"}},
		ClaimedSubnets: []GossipClaimedSubnet{
			{Subnet: "100.64.10.0/24", NodeID: "ms10", Hop: 0},
		},
	})

	m.recomputeRoutes()

	owners := domainTreeOwners(m.GetDomainRoutes(), "git.example.com")
	sort.Strings(owners)
	if len(owners) != 2 || owners[0] != "ms10" || owners[1] != "ms9" {
		t.Fatalf("admin tree owners = %v, want [ms10 ms9]", owners)
	}

	info := m.BuildGossipInfo()
	var relayed []string
	for _, ds := range info.DomainSuffixes {
		if ds.Suffix == "git.example.com" {
			relayed = append(relayed, ds.NodeID)
		}
	}
	sort.Strings(relayed)
	if len(relayed) != 2 || relayed[0] != "ms10" || relayed[1] != "ms9" {
		t.Fatalf("relayed domain suffixes = %v, want [ms10 ms9]", relayed)
	}
}

// TestLocalDomainSuffixResolvesLocally verifies that a node declaring a
// suffix still resolves it with its own Fake-IP pool even when peers declare
// the same suffix, while the admin tree lists every owner.
func TestLocalDomainSuffixResolvesLocally(t *testing.T) {
	m := newTestMeshManagerWithDomains(t, "self", "100.64.1.0/24", []string{"git.example.com"})

	ms9 := newMockPeerSender("ms9")
	m.topology.RegisterPeer(ms9)
	m.topology.UpdateGossip(ms9, GossipInfo{
		DomainSuffixes: []GossipDomainSuffix{{Suffix: "git.example.com", NodeID: "ms9"}},
		ClaimedSubnets: []GossipClaimedSubnet{
			{Subnet: "100.64.9.0/24", NodeID: "ms9", Hop: 0},
		},
	})

	m.recomputeRoutes()

	owners := domainTreeOwners(m.GetDomainRoutes(), "git.example.com")
	sort.Strings(owners)
	if len(owners) != 2 || owners[0] != "ms9" || owners[1] != "self" {
		t.Fatalf("admin tree owners = %v, want [ms9 self]", owners)
	}

	subnet, needsFail := m.ResolveDomainSubnet(nil, "git.example.com")
	if subnet != nil || needsFail {
		t.Fatalf("local suffix resolved to remote subnet %v (needsFail=%v), want local pool", subnet, needsFail)
	}
}

// TestDomainSelectionStaticExclusive verifies domain routing mirrors prefix
// routing: a static owner wins outright, dynamic owners only participate when
// no static entry exists.
func TestDomainSelectionStaticExclusive(t *testing.T) {
	m := newTestMeshManagerWithDomains(t, "self", "100.64.1.0/24", nil)
	entries := []RouteEntry{
		{NodeID: "ms10", Source: RouteSourceDynamic},
		{NodeID: "ms9", Source: RouteSourceStatic},
	}

	for i := 0; i < 64; i++ {
		suffix := fmt.Sprintf("site%d.example.com", i)
		if got := m.selectEgressNodeIDForDomain(nil, suffix, entries); got != "ms9" {
			t.Fatalf("suffix %s selected dynamic owner %q despite static entry", suffix, got)
		}
	}
}

// TestDomainSelectionKeysByMatchedSuffix: one client's different subdomains
// under the same advertised suffix resolve to the same owner (route identity =
// matched suffix, not full qname).
func TestDomainSelectionKeysByMatchedSuffix(t *testing.T) {
	m := newTestMeshManagerWithDomains(t, "self", "100.64.1.0/24", nil)
	ms9 := newMockPeerSender("ms9")
	ms10 := newMockPeerSender("ms10")
	m.topology.RegisterPeer(ms9)
	m.topology.RegisterPeer(ms10)
	m.topology.UpdateGossip(ms9, GossipInfo{
		DomainSuffixes: []GossipDomainSuffix{{Suffix: "googlevideo.com", NodeID: "ms9"}},
		ClaimedSubnets: []GossipClaimedSubnet{{Subnet: "100.64.9.0/24", NodeID: "ms9", Hop: 0}},
	})
	m.topology.UpdateGossip(ms10, GossipInfo{
		DomainSuffixes: []GossipDomainSuffix{{Suffix: "googlevideo.com", NodeID: "ms10"}},
		ClaimedSubnets: []GossipClaimedSubnet{{Subnet: "100.64.10.0/24", NodeID: "ms10", Hop: 0}},
	})
	m.recomputeRoutes()

	src := net.ParseIP("203.0.113.88")
	sub1, _ := m.ResolveDomainSubnet(src, "rr1---sn.googlevideo.com")
	sub2, _ := m.ResolveDomainSubnet(src, "rr2---sn.googlevideo.com")
	if sub1 == nil || sub2 == nil {
		t.Fatalf("suffix not resolved: %v / %v", sub1, sub2)
	}
	if sub1.String() != sub2.String() {
		t.Fatalf("subdomains of one suffix split across owners: %s vs %s", sub1, sub2)
	}
	// Case and trailing dot normalisation must not change the route identity.
	sub3, _ := m.ResolveDomainSubnet(src, "RR3---SN.GoOgLeVideo.COM.")
	if sub3 == nil || sub3.String() != sub1.String() {
		t.Fatalf("normalised qname resolved differently: %v vs %v", sub3, sub1)
	}
}

func TestMatchedDomainSuffix(t *testing.T) {
	suffix := "googlevideo.com"
	cases := []struct {
		domain string
		want   string
	}{
		{"rr1---sn.googlevideo.com", suffix},
		{"RR1---SN.GoOgLeVideo.COM.", suffix},
		{"googlevideo.com", suffix},
	}
	for _, tc := range cases {
		got := matchedDomainSuffix(tc.domain, len(suffix))
		if got != tc.want {
			t.Fatalf("matchedDomainSuffix(%q, %d) = %q, want %q", tc.domain, len(suffix), got, tc.want)
		}
	}
}
