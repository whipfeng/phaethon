package mesh

import (
	"net"
	"testing"

	"gvisor.dev/gvisor/pkg/tcpip"
)

// TestRouteSelectorInnerMTUBudget locks the selector -> RouteDecision.InnerMTU
// wiring for both mesh branches. The fork derives TCP MSS and inner
// fragmentation from this value, so a regression here (e.g. dropping InnerMTU
// or losing MeshEgress) silently restores 1400-byte inner packets on a narrow
// office-line path.
func TestRouteSelectorInnerMTUBudget(t *testing.T) {
	tests := []struct {
		name      string
		res       SelectRouteResult
		wantInner uint32
		wantIPIP  bool
	}{
		{
			name:      "declared narrow leg branch 2",
			res:       SelectRouteResult{LinkNIC: 7, LegMTU: 1280},
			wantInner: 1189,
		},
		{
			name:      "undeclared path keeps overlay budget",
			res:       SelectRouteResult{LinkNIC: 7},
			wantInner: 1400,
		},
		{
			name:      "declared wide path keeps overlay budget",
			res:       SelectRouteResult{LinkNIC: 7, LegMTU: 1500},
			wantInner: 1400,
		},
		{
			name: "ipip narrow leg branch 3",
			res: SelectRouteResult{
				LinkNIC:   7,
				LegMTU:    1280,
				NeedIPIP:  true,
				EgressEIP: net.IP{100, 218, 0, 3},
			},
			wantInner: 1189,
			wantIPIP:  true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sel := NewRouteSelector(&RouteSelectorConfig{
				SelectRoute: func(src, dst net.IP) (SelectRouteResult, bool) {
					return tc.res, true
				},
			})
			d := sel(tcpip.Address{}, tcpip.AddrFrom4([4]byte{100, 212, 0, 1}))
			if d.EgressNIC != 7 || !d.MeshEgress || d.NeedIPIP != tc.wantIPIP || d.InnerMTU != tc.wantInner {
				t.Fatalf("decision = {egress=%d mesh=%v ipip=%v inner=%d}, want {7 true %v %d}",
					d.EgressNIC, d.MeshEgress, d.NeedIPIP, d.InnerMTU, tc.wantIPIP, tc.wantInner)
			}
		})
	}
}
