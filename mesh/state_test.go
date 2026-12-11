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

// TestValidateSubnetInNetwork：subnet 必须完全落在 network 内，且不能比 network 更宽。
func TestValidateSubnetInNetwork(t *testing.T) {
	network := mustCIDR(t, "192.0.2.0/24")
	for _, s := range []string{"192.0.2.0/28", "192.0.2.16/28", "192.0.2.240/28"} {
		if err := ValidateSubnetInNetwork(mustCIDR(t, s), network); err != nil {
			t.Fatalf("%s should be inside /24: %v", s, err)
		}
	}
	for _, s := range []string{"198.51.100.0/24", "192.0.2.0/23"} {
		if err := ValidateSubnetInNetwork(mustCIDR(t, s), network); err == nil {
			t.Fatalf("%s should be rejected", s)
		}
	}
	if err := ValidateSubnetInNetwork(mustCIDR(t, "2001:db8::/32"), network); err == nil {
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
