package dialer

import "testing"

// TestWSEnabledForDefault verifies WebSocket carrier selection: unset means
// try-WS-first (the active side chooses the carrier for the whole P2P session),
// explicit off forces HTTP, and a name list is an allowlist.
func TestWSEnabledForDefault(t *testing.T) {
	cases := []struct {
		name  string
		env   string
		proxy string
		want  bool
	}{
		{"default_on", "", "proxy-a", true},
		{"explicit_off", "0", "proxy-a", false},
		{"off_word", "off", "proxy-a", false},
		{"explicit_on", "1", "proxy-a", true},
		{"auto", "auto", "proxy-a", true},
		{"all", "all", "proxy-a", true},
		{"allowlist_hit", "MB_HT,proxy-a", "proxy-a", true},
		{"allowlist_miss", "MB_HT", "proxy-a", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PHAETHON_HT_WS", tc.env)
			if got := wsEnabledFor(tc.proxy); got != tc.want {
				t.Fatalf("wsEnabledFor(%q) with env %q = %v, want %v", tc.proxy, tc.env, got, tc.want)
			}
		})
	}
}
