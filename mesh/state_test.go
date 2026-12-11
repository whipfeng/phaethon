package mesh

import (
	"net"
	"testing"
)

func mustCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatalf("parse %s: %v", s, err)
	}
	return n
}

// TestValidateNodeSubnet：节点 subnet 可为任意 CIDR，但必须是 IPv4 且至少 /28
// （需容纳 .1/.2/.3/.4/.9 固定偏移）；不要求落在任何 network 池内。
func TestValidateNodeSubnet(t *testing.T) {
	for _, s := range []string{"192.0.2.0/28", "10.1.0.0/16", "172.20.5.0/24"} {
		if err := ValidateNodeSubnet(mustCIDR(t, s)); err != nil {
			t.Fatalf("%s should be valid: %v", s, err)
		}
	}
	for _, s := range []string{"192.0.2.0/29", "192.0.2.0/30"} {
		if err := ValidateNodeSubnet(mustCIDR(t, s)); err == nil {
			t.Fatalf("%s should be rejected (needs /28 or larger)", s)
		}
	}
	if err := ValidateNodeSubnet(mustCIDR(t, "2001:db8::/32")); err == nil {
		t.Fatal("IPv6 subnet must be rejected")
	}
}

// TestAllocateSubnetAvoidsUsed：接近占满时仍能通过顺序兜底分配最后一个空闲段。
func TestAllocateSubnetAvoidsUsed(t *testing.T) {
	network := mustCIDR(t, "192.0.2.0/24")
	used := make(map[string]bool)
	for i := 0; i < 15; i++ {
		used[net.IPv4(192, 0, 2, byte(i*16)).String()+"/28"] = true
	}
	got, err := AllocateSubnet(network, 28, used)
	if err != nil {
		t.Fatalf("allocate: %v", err)
	}
	if got != "192.0.2.240/28" {
		t.Fatalf("got %s, want 192.0.2.240/28", got)
	}
}

// TestAllocateSubnetExhausted：全占满时必须报错，不能返回重复段。
func TestAllocateSubnetExhausted(t *testing.T) {
	network := mustCIDR(t, "192.0.2.0/24")
	used := make(map[string]bool)
	for i := 0; i < 16; i++ {
		used[net.IPv4(192, 0, 2, byte(i*16)).String()+"/28"] = true
	}
	if got, err := AllocateSubnet(network, 28, used); err == nil {
		t.Fatalf("expected exhaustion, got %s", got)
	}
}
