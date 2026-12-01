package mesh

import "testing"

// effectiveLegMTU merges the operator anchor and the probe-confirmed value:
// 0 means "not set" and never constrains the other. When both are present the
// tighter one wins (design §12.1: 生效预算 = min(声明, 确认)).
func TestEffectiveLegMTU(t *testing.T) {
	cases := []struct {
		name      string
		declared  uint16
		confirmed uint16
		want      uint16
	}{
		{"both undeclared", 0, 0, 0},
		{"declared only", 1280, 0, 1280},
		{"confirmed only", 0, 1400, 1400},
		{"confirmed tighter", 1400, 1300, 1300},
		{"declared tighter", 1280, 1400, 1280},
		{"equal", 1400, 1400, 1400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := effectiveLegMTU(tc.declared, tc.confirmed); got != tc.want {
				t.Fatalf("effectiveLegMTU(%d, %d) = %d, want %d",
					tc.declared, tc.confirmed, got, tc.want)
			}
		})
	}
}
