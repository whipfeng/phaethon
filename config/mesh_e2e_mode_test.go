package config

import "testing"

func TestGetE2EMode(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", E2EModeOff},
		{"off", E2EModeOff},
		{"0", E2EModeOff},
		{"optional", E2EModeOptional},
		{"OPTIONAL", E2EModeOptional},
		{"required", E2EModeRequired},
		{" Required ", E2EModeRequired},
		{"bogus", E2EModeRequired}, // unknown fails closed
	}
	for _, c := range cases {
		if got := (&MeshConfig{E2EMode: c.in}).GetE2EMode(); got != c.want {
			t.Fatalf("GetE2EMode(%q)=%q want %q", c.in, got, c.want)
		}
	}
	if got := (*MeshConfig)(nil).GetE2EMode(); got != E2EModeOff {
		t.Fatalf("nil GetE2EMode=%q want off", got)
	}
}

func TestResolveE2EMode(t *testing.T) {
	cases := []struct {
		name        string
		cfg         *MeshConfig
		legacy      string
		hasIdentity bool
		wantMode    string
		wantSource  string
	}{
		{"db wins over legacy", &MeshConfig{E2EMode: "required"}, "optional", true, E2EModeRequired, "db"},
		{"explicit off wins", &MeshConfig{E2EMode: "off"}, "required", true, E2EModeOff, "db"},
		{"legacy migration", &MeshConfig{}, "optional", true, E2EModeOptional, "legacy"},
		{"legacy off", &MeshConfig{}, "0", true, E2EModeOff, "legacy"},
		{"secure default", &MeshConfig{}, "", true, E2EModeRequired, "default"},
		{"no identity default", &MeshConfig{}, "", false, E2EModeOff, "default"},
	}
	for _, c := range cases {
		mode, source := c.cfg.ResolveE2EMode(c.legacy, c.hasIdentity)
		if mode != c.wantMode || source != c.wantSource {
			t.Fatalf("%s: got (%s,%s) want (%s,%s)", c.name, mode, source, c.wantMode, c.wantSource)
		}
	}
}
