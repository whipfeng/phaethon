package config

import "testing"

func TestGetSubnetPrefixLen(t *testing.T) {
	if got := (*MeshConfig)(nil).GetSubnetPrefixLen(); got != 0 {
		t.Fatalf("nil = %d, want 0", got)
	}
	if got := (&MeshConfig{}).GetSubnetPrefixLen(); got != 0 {
		t.Fatalf("empty = %d, want 0", got)
	}
	if got := (&MeshConfig{SubnetPrefixLen: 20}).GetSubnetPrefixLen(); got != 20 {
		t.Fatalf("20 = %d", got)
	}
	for _, v := range []int{7, 31, 64} {
		if got := (&MeshConfig{SubnetPrefixLen: v}).GetSubnetPrefixLen(); got != 0 {
			t.Fatalf("%d should normalize to 0, got %d", v, got)
		}
	}
}
