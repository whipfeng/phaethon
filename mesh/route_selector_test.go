package mesh

import (
	"net"
	"testing"

	"gvisor.dev/gvisor/pkg/tcpip"
)

func TestRouteSelectorLocalStack(t *testing.T) {
	_, subnet, err := net.ParseCIDR("100.64.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	vip := tcpip.AddrFrom4([4]byte{100, 64, 0, 1})
	gip := tcpip.AddrFrom4([4]byte{100, 64, 0, 3})
	fakeIP := tcpip.AddrFrom4([4]byte{100, 64, 0, 42})
	selector := NewRouteSelector(&RouteSelectorConfig{
		LocalSubnet: subnet,
		LocalVIP:    vip,
		LocalGIP:    gip,
		IsFakeIP: func(ip net.IP) bool {
			return ip.Equal(fakeIP.AsSlice())
		},
	})

	tests := []struct {
		name       string
		dst        tcpip.Address
		localStack bool
	}{
		{name: "VIP is conntrack transit", dst: vip, localStack: false},
		{name: "GIP is local service", dst: gip, localStack: true},
		{name: "fake IP is local proxy entry", dst: fakeIP, localStack: true},
		{name: "unrouted destination is local proxy entry", dst: tcpip.AddrFrom4([4]byte{192, 0, 2, 1}), localStack: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decision := selector(tcpip.Address{}, test.dst)
			if decision.EgressNIC != 1 {
				t.Fatalf("EgressNIC = %d, want 1", decision.EgressNIC)
			}
			if decision.LocalStack != test.localStack {
				t.Fatalf("LocalStack = %t, want %t", decision.LocalStack, test.localStack)
			}
		})
	}
}

// TestRouteSelectorMeshUnreachableDrops pins D27: an assigned mesh subnet with
// no usable route must be dropped (Drop=true, LocalStack=false), never
// delivered to the local TCP forwarder.
func TestRouteSelectorMeshUnreachableDrops(t *testing.T) {
	_, localSubnet, err := net.ParseCIDR("100.64.1.0/24")
	if err != nil {
		t.Fatal(err)
	}
	_, peerSubnet, err := net.ParseCIDR("100.64.2.0/24")
	if err != nil {
		t.Fatal(err)
	}
	dst := tcpip.AddrFrom4([4]byte{100, 64, 2, 9})
	var notified []net.IP
	selector := NewRouteSelector(&RouteSelectorConfig{
		LocalSubnet: localSubnet,
		SelectRoute: func(src, dst net.IP) (SelectRouteResult, bool) {
			return SelectRouteResult{}, false
		},
		IsMeshSubnet: func(ip net.IP) bool {
			return peerSubnet.Contains(ip)
		},
		OnMeshUnreachable: func(ip net.IP) {
			notified = append(notified, ip)
		},
	})

	decision := selector(tcpip.Address{}, dst)
	if !decision.Drop {
		t.Fatal("mesh unreachable destination must set Drop=true")
	}
	if decision.LocalStack {
		t.Fatal("mesh unreachable destination must not set LocalStack=true")
	}
	if decision.Cacheable {
		t.Fatal("mesh unreachable drop must not be cached")
	}
	if len(notified) != 1 || !notified[0].Equal(net.IP{100, 64, 2, 9}) {
		t.Fatalf("OnMeshUnreachable calls = %v, want [100.64.2.9]", notified)
	}
}

// TestRouteSelectorMarksMeshEgress pins that every SelectRoute forwarding
// decision — direct LinkNIC (branch 2) and IPIP (branch 3) alike — carries the
// overlay inner budget via MeshEgress, while local branches do not. A branch-2
// decision without it falls back to the LinkNIC MTU and lets UDP/ICMP frames
// overshoot the UDP leg's datagram limit.
func TestRouteSelectorMarksMeshEgress(t *testing.T) {
	_, localSubnet, err := net.ParseCIDR("100.64.1.0/24")
	if err != nil {
		t.Fatal(err)
	}
	meshDst := tcpip.AddrFrom4([4]byte{100, 64, 5, 7})

	for _, needIPIP := range []bool{false, true} {
		selector := NewRouteSelector(&RouteSelectorConfig{
			LocalSubnet: localSubnet,
			SelectRoute: func(src, dst net.IP) (SelectRouteResult, bool) {
				return SelectRouteResult{
					LinkNIC:   3,
					NeedIPIP:  needIPIP,
					EgressEIP: net.IP{100, 64, 5, 4},
				}, true
			},
		})
		decision := selector(tcpip.Address{}, meshDst)
		if decision.EgressNIC != 3 {
			t.Fatalf("needIPIP=%v: EgressNIC = %d, want 3", needIPIP, decision.EgressNIC)
		}
		if decision.NeedIPIP != needIPIP {
			t.Fatalf("needIPIP=%v: decision.NeedIPIP = %v", needIPIP, decision.NeedIPIP)
		}
		if !decision.MeshEgress {
			t.Fatalf("needIPIP=%v: MeshEgress = false, want true", needIPIP)
		}
	}

	localDst := tcpip.AddrFrom4([4]byte{100, 64, 1, 3})
	local := NewRouteSelector(&RouteSelectorConfig{LocalSubnet: localSubnet})(tcpip.Address{}, localDst)
	if local.MeshEgress {
		t.Fatalf("local subnet decision: MeshEgress = true, want false")
	}
}

// TestRouteSelectorPropagatesSource pins down that the selector hands the
// packet source to SelectRoute unchanged. The receive-path probe
// (RouteSelectorLocalStack) and the forwarding path must share one decision
// key, otherwise a source-aware owner gets cached under a source-less key.
func TestRouteSelectorPropagatesSource(t *testing.T) {
	_, localSubnet, err := net.ParseCIDR("100.64.1.0/24")
	if err != nil {
		t.Fatal(err)
	}
	var gotSrc, gotDst net.IP
	calls := 0
	selector := NewRouteSelector(&RouteSelectorConfig{
		LocalSubnet: localSubnet,
		SelectRoute: func(src, dst net.IP) (SelectRouteResult, bool) {
			calls++
			gotSrc, gotDst = src, dst
			return SelectRouteResult{
				LinkNIC:   2,
				NeedIPIP:  true,
				EgressEIP: net.IP{100, 64, 1, 4},
			}, true
		},
	})

	src := tcpip.AddrFrom4([4]byte{192, 168, 1, 5})
	dst := tcpip.AddrFrom4([4]byte{10, 161, 88, 9})
	selector(src, dst)
	if calls != 1 {
		t.Fatalf("SelectRoute calls = %d, want 1", calls)
	}
	if !gotSrc.Equal(net.IP{192, 168, 1, 5}) {
		t.Fatalf("SelectRoute src = %v, want 192.168.1.5", gotSrc)
	}
	if !gotDst.Equal(net.IP{10, 161, 88, 9}) {
		t.Fatalf("SelectRoute dst = %v, want 192.0.2.9", gotDst)
	}

	selector(tcpip.Address{}, dst)
	if calls != 2 {
		t.Fatalf("SelectRoute calls = %d, want 2", calls)
	}
	if gotSrc != nil {
		t.Fatalf("SelectRoute src for zero Address = %v, want nil", gotSrc)
	}
}
