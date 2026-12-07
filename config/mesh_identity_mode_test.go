package config

import "testing"

// TestGetIdentityMode：缺省 optional；仅显式 required 生效；未知值归一 optional。
func TestGetIdentityMode(t *testing.T) {
	if got := (&MeshConfig{}).GetIdentityMode(); got != IdentityModeOptional {
		t.Fatalf("default = %q, want optional", got)
	}
	if got := (&MeshConfig{IdentityMode: IdentityModeRequired}).GetIdentityMode(); got != IdentityModeRequired {
		t.Fatalf("required = %q", got)
	}
	if got := (&MeshConfig{IdentityMode: "bogus"}).GetIdentityMode(); got != IdentityModeOptional {
		t.Fatalf("bogus = %q, want optional（未知值归一）", got)
	}
	if got := (*MeshConfig)(nil).GetIdentityMode(); got != IdentityModeOptional {
		t.Fatalf("nil receiver = %q, want optional", got)
	}
}
