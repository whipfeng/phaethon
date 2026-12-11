package mesh

import (
	"net"
	"testing"
)

// TestRouteKindAndMeshMembership：mesh 内/外部按“地址是否属于已分配节点 subnet”
// 判定，不再看是否落在 network 池里。池可以任意规划，节点网段不必同属一个池。
func TestRouteKindAndMeshMembership(t *testing.T) {
	m := NewMeshManager("self", net.ParseIP("198.51.100.1"), nil,
		mustCIDR(t, "198.51.100.0/28"), "198.51.100.0/28", nil, nil,
		mustCIDR(t, "198.51.100.0/24"), 28)

	// peerB 的节点 subnet 与一条“落在池内但不是节点网段”的外部前缀。
	m.topology.mu.Lock()
	if ok, _ := m.topology.upsertLSALocked(&NodeLSA{
		Type: LSATypeTopology, Origin: "peerB", Version: 1,
		Subnet: "198.51.100.16/28",
		Routes: []string{"198.51.100.128/25"},
	}); !ok {
		m.topology.mu.Unlock()
		t.Fatal("peerB LSA not accepted")
	}
	m.topology.mu.Unlock()
	m.recomputeRoutes()

	routes := m.RouteTableRoutes()
	find := func(prefix string) *MeshRoute {
		for i := range routes {
			if routes[i].Prefix.String() == prefix {
				return &routes[i]
			}
		}
		return nil
	}
	if r := find("198.51.100.16/28"); r == nil || r.Kind != RouteKindMeshSubnet {
		t.Fatalf("peerB subnet route = %+v, want MeshSubnet", r)
	}
	if r := find("198.51.100.128/25"); r == nil || r.Kind != RouteKindAdvertised {
		t.Fatalf("advertised-in-pool route = %+v, want Advertised", r)
	}

	if !m.IsMeshSubnetAddress(net.ParseIP("198.51.100.17")) {
		t.Fatal("peerB subnet address must be mesh-internal")
	}
	if !m.IsMeshSubnetAddress(net.ParseIP("198.51.100.1")) {
		t.Fatal("own subnet address must be mesh-internal")
	}
	if m.IsMeshSubnetAddress(net.ParseIP("198.51.100.129")) {
		t.Fatal("advertised address inside the pool must NOT be mesh-internal")
	}
}

// TestPrefixShadowRule：广告前缀等于或比节点 subnet 更具体时拒绝（会抢占），
// 严格超网允许（LPM 仍优先节点 subnet）。
func TestPrefixShadowRule(t *testing.T) {
	m := NewMeshManager("self", net.ParseIP("198.51.100.1"), nil,
		mustCIDR(t, "198.51.100.0/28"), "198.51.100.0/28", nil, nil,
		mustCIDR(t, "198.51.100.0/24"), 28)
	authorized := []SubnetOwner{{NodeID: "peerB", Subnet: mustCIDR(t, "198.51.100.16/28")}}

	conflicts := []string{
		"198.51.100.16/28", // equal
		"198.51.100.16/29", // more specific
	}
	for _, p := range conflicts {
		if _, conflict := m.prefixOverlapsMeshSubnet("peerA", p, authorized); !conflict {
			t.Fatalf("%s must be rejected (shadows node subnet)", p)
		}
	}
	allowed := []string{
		"198.51.100.0/24", // strict supernet
		"0.0.0.0/0",       // default route
		"203.0.113.0/24",  // unrelated
	}
	for _, p := range allowed {
		if _, conflict := m.prefixOverlapsMeshSubnet("peerA", p, authorized); conflict {
			t.Fatalf("%s must be allowed (no shadow)", p)
		}
	}
}
