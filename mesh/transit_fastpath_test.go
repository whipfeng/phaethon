package mesh

import (
	"net"
	"testing"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

func fastPathFrame(dst net.IP) []byte {
	f := make([]byte, 20)
	f[0] = 0x45 // IPv4, IHL=5
	f[8] = 64   // TTL
	f[9] = 6    // TCP
	copy(f[12:16], net.IPv4(100, 212, 0, 1).To4())
	copy(f[16:20], dst.To4())
	return f
}

func newFastPathMesh(sender PeerSender) *MeshManager {
	_, subnet, _ := net.ParseCIDR("100.0.0.0/16")
	m := &MeshManager{nodeID: "qg", subnet: subnet}
	m.routeTable.Store(&routeTable{
		bestPaths: map[string]dijkstraResult{
			"jf": {NextHop: "jf"},
			"vm": {NextHop: "vm"},
		},
		subnetOwner: map[[4]byte]string{
			{100, 0, 0, 0}:   "qg",
			{100, 2, 0, 0}:   "jf",
			{100, 212, 0, 0}: "vm",
		},
		nextHopSenders: map[string]PeerSender{"jf": sender, "vm": sender},
	})
	return m
}

func TestTransitFastPathForwards(t *testing.T) {
	sender := &fakePeerSender{}
	m := newFastPathMesh(sender)
	frame := fastPathFrame(net.IPv4(100, 2, 0, 10))
	released := 0

	if !m.tryTransitFastPath("vm", nil, net.IPv4(100, 2, 0, 10), frame, func() { released++ }) {
		t.Fatal("transit frame was not fast-pathed")
	}
	if len(sender.sent) != 1 {
		t.Fatalf("sent %d frames, want 1", len(sender.sent))
	}
	out := sender.sent[0]
	if out[8] != 63 {
		t.Fatalf("TTL = %d, want 63", out[8])
	}
	if ipv4HeaderChecksum(out[:20]) != 0 {
		t.Fatalf("header checksum invalid after rewrite")
	}
	if released != 1 {
		t.Fatalf("release called %d times, want 1", released)
	}
	if frame[8] != 64 {
		t.Fatalf("original frame mutated: TTL=%d", frame[8])
	}
}

func TestTransitFastPathFallsBack(t *testing.T) {
	sender := &fakePeerSender{}
	m := newFastPathMesh(sender)

	cases := []struct {
		name   string
		from   string
		dst    net.IP
		mutate func([]byte)
	}{
		{"local destination", "vm", net.IPv4(100, 0, 0, 5), nil},
		{"unknown destination", "vm", net.IPv4(10, 1, 2, 3), nil},
		{"next hop is sender", "jf", net.IPv4(100, 2, 0, 10), nil},
		{"ttl exhausted", "vm", net.IPv4(100, 2, 0, 10), func(f []byte) { f[8] = 1 }},
	}
	for _, tc := range cases {
		if tc.name == "local destination" {
			// dst lives in our own /16 (owner==self) -> local delivery
			tc.dst = net.IPv4(100, 0, 0, 5)
		}
		frame := fastPathFrame(tc.dst)
		if tc.mutate != nil {
			tc.mutate(frame)
		}
		released := 0
		if m.tryTransitFastPath(tc.from, nil, tc.dst, frame, func() { released++ }) {
			t.Fatalf("%s: unexpectedly fast-pathed", tc.name)
		}
		if released != 0 {
			t.Fatalf("%s: release called on fallback", tc.name)
		}
	}
	if len(sender.sent) != 0 {
		t.Fatalf("fallback cases sent %d frames", len(sender.sent))
	}
}

func TestTransitFastPathMTUGate(t *testing.T) {
	// 2026-12-02 语义修正：门按【下一跳 LinkNIC 的 LegMTU】约束（UDP 腿数据报
	// 限制），TCP 隧道未声明（LegMTU=0）不限——路径级 PathMTU 基线填充曾让
	// TCP 隧道转发也触发 netstack 分片回退，bulk 吞吐崩塌（edge-c 事故）。
	sender := &fakePeerSender{}
	jfSubnet := &net.IPNet{IP: net.ParseIP("100.71.0.0").To4(), Mask: net.CIDRMask(16, 32)}
	sender.linkNIC = NewLinkNIC(7, sender, "jf", jfSubnet)
	sender.linkNIC.SetLegMTU(1280)
	m := newFastPathMesh(sender)
	rt := m.getRouteTable()
	rt.bestPaths["jf"] = dijkstraResult{NextHop: "jf", PathMTU: 1280}

	budget := int(InnerBudgetForPath(1280)) // 1189 for 1280

	small := fastPathFrame(net.IPv4(100, 2, 0, 10))
	if !m.tryTransitFastPath("vm", nil, net.IPv4(100, 2, 0, 10), small, func() {}) {
		t.Fatal("within-budget frame should fast-path")
	}
	if m.transitMTUBypass.Load() != 0 {
		t.Fatal("bypass must not increment for a within-budget frame")
	}

	big := make([]byte, budget+1)
	big[0] = 0x45
	big[8] = 64
	big[9] = 6
	copy(big[12:16], net.IPv4(100, 212, 0, 1).To4())
	copy(big[16:20], net.IPv4(100, 2, 0, 10).To4())
	if m.tryTransitFastPath("vm", nil, net.IPv4(100, 2, 0, 10), big, func() {}) {
		t.Fatal("over-budget frame must fall back to netstack")
	}
	if m.transitMTUBypass.Load() != 1 {
		t.Fatalf("bypass = %d, want 1", m.transitMTUBypass.Load())
	}

	// 下一跳未声明（TCP 隧道，LegMTU=0）→ 不设门，大帧直通快速路径。
	sender.linkNIC.SetLegMTU(0)
	rt.bestPaths["jf"] = dijkstraResult{NextHop: "jf"} // undeclared
	if !m.tryTransitFastPath("vm", nil, net.IPv4(100, 2, 0, 10), big, func() {}) {
		t.Fatal("undeclared next hop must not gate (TCP tunnel carries any size)")
	}
	if m.transitMTUBypass.Load() != 1 {
		t.Fatalf("undeclared next hop 不应计数 bypass，现 %d", m.transitMTUBypass.Load())
	}
}

// recordingDispatcher captures what the transit gate injects into a LinkNIC.
type recordingDispatcher struct {
	pkts [][]byte
}

func (d *recordingDispatcher) DeliverNetworkPacket(_ tcpip.NetworkProtocolNumber, pkt *stack.PacketBuffer) {
	b := pkt.ToBuffer()
	d.pkts = append(d.pkts, b.Flatten())
}
func (d *recordingDispatcher) DeliverLinkPacket(tcpip.NetworkProtocolNumber, *stack.PacketBuffer) {}

// TestTransitFastPathMTUGateIPIPReframe locks the IPIP fallback: an over-budget
// IPIP outer frame must never be forwarded as-is (outer fragmentation is a
// PMTU blackhole). It is decapsulated and the inner is re-injected for the same
// in-stack fragmentation the source path uses.
func TestTransitFastPathMTUGateIPIPReframe(t *testing.T) {
	sender := &fakePeerSender{}
	jfSubnet := &net.IPNet{IP: net.ParseIP("100.71.0.0").To4(), Mask: net.CIDRMask(16, 32)}
	sender.linkNIC = NewLinkNIC(7, sender, "jf", jfSubnet)
	sender.linkNIC.SetLegMTU(1280)
	m := newFastPathMesh(sender)
	rt := m.getRouteTable()
	rt.bestPaths["jf"] = dijkstraResult{NextHop: "jf", PathMTU: 1280}

	inner := make([]byte, int(InnerBudgetForPath(1280))+1) // over budget
	inner[0] = 0x45
	inner[8] = 64
	inner[9] = 6 // TCP: a plain inner packet, not another IPIP layer
	copy(inner[12:16], net.IPv4(100, 212, 0, 1).To4())
	copy(inner[16:20], net.IPv4(100, 2, 0, 10).To4())

	outer := make([]byte, 20+len(inner))
	outer[0] = 0x45
	outer[2], outer[3] = byte(len(outer)>>8), byte(len(outer))
	outer[8] = 64
	outer[9] = 4 // IPIP
	copy(outer[12:16], net.IPv4(100, 212, 0, 1).To4())
	copy(outer[16:20], net.IPv4(100, 2, 0, 3).To4()) // jf EIP
	copy(outer[20:], inner)

	ingress := NewLinkNIC(9, sender, "vm", nil)
	disp := &recordingDispatcher{}
	ingress.Attach(disp)

	released := 0
	if !m.tryTransitFastPath("vm", ingress, net.IPv4(100, 2, 0, 3), outer, func() { released++ }) {
		t.Fatal("over-budget IPIP frame should be handled (decapped + re-injected), not fast-pathed")
	}
	if released != 1 {
		t.Fatalf("release called %d times, want 1", released)
	}
	if len(sender.sent) != 0 {
		t.Fatalf("outer IPIP frame must not be forwarded as-is, sent %d", len(sender.sent))
	}
	if len(disp.pkts) != 1 {
		t.Fatalf("injected %d packets, want 1", len(disp.pkts))
	}
	if got := disp.pkts[0]; len(got) != len(inner) || got[9] != 6 {
		t.Fatalf("injected payload is not the inner packet: len=%d proto=%d", len(got), got[9])
	}
	if m.transitMTUBypass.Load() != 1 || m.transitIpipReframe.Load() != 1 {
		t.Fatalf("bypass=%d reframe=%d, want 1/1", m.transitMTUBypass.Load(), m.transitIpipReframe.Load())
	}
}

func TestInnerBudgetForPath(t *testing.T) {
	cases := []struct {
		in   uint16
		want uint32
	}{
		{0, 1400}, {1492, 1400}, {1500, 1400},
		{1280, 1189}, {1328, 1237}, {1400, 1309},
		{600, 576},
	}
	for _, c := range cases {
		if got := InnerBudgetForPath(c.in); got != c.want {
			t.Fatalf("InnerBudgetForPath(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestMinPathMTU(t *testing.T) {
	cases := []struct {
		a, b, want uint16
	}{
		{0, 1280, 1280}, {1300, 0, 1300}, {1400, 1280, 1280}, {0, 0, 0}, {1280, 1328, 1280},
	}
	for _, c := range cases {
		if got := minPathMTU(c.a, c.b); got != c.want {
			t.Fatalf("minPathMTU(%d,%d) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestNormaliseUndirectedLegMTU(t *testing.T) {
	g := &TopologyGraph{
		Nodes: map[string]bool{"a": true, "b": true, "c": true, "d": true, "e": true, "f": true},
		Edges: map[string]map[string][]*LinkQualityInfo{
			"a": {"b": {{From: "a", To: "b"}}},
			"b": {"a": {{From: "b", To: "a", LegMTU: 1280}}},
			"c": {"d": {{From: "c", To: "d", LegMTU: 1300}}},
			"d": {"c": {{From: "d", To: "c", LegMTU: 1400}}},
			"e": {"f": {{From: "e", To: "f"}}},
			"f": {"e": {{From: "f", To: "e"}}},
		},
	}
	g.normaliseUndirectedLegMTU()

	legMTU := func(from, to string) uint16 { return g.Edges[from][to][0].LegMTU }
	// Declared on one side only: both directions inherit it.
	if got := legMTU("a", "b"); got != 1280 {
		t.Fatalf("a->b = %d, want 1280", got)
	}
	if got := legMTU("b", "a"); got != 1280 {
		t.Fatalf("b->a = %d, want 1280", got)
	}
	// Both sides declare: minimum wins on both directions.
	if got := legMTU("c", "d"); got != 1300 {
		t.Fatalf("c->d = %d, want 1300", got)
	}
	if got := legMTU("d", "c"); got != 1300 {
		t.Fatalf("d->c = %d, want 1300", got)
	}
	// Neither side declares: stays unconstrained.
	if got := legMTU("e", "f"); got != 0 {
		t.Fatalf("e->f = %d, want 0", got)
	}
	if got := legMTU("f", "e"); got != 0 {
		t.Fatalf("f->e = %d, want 0", got)
	}
}

func TestDijkstraPathMTUInheritsReverseDeclaration(t *testing.T) {
	// vm -> qg (undeclared) -> mb, where the narrow budget is declared only on
	// mb's outbound leg toward qg. After normalisation vm must see 1280 on the
	// qg->mb edge even though qg itself declared nothing.
	g := &TopologyGraph{
		Nodes: map[string]bool{"vm": true, "qg": true, "mb": true},
		Edges: map[string]map[string][]*LinkQualityInfo{
			"vm": {"qg": {{From: "vm", To: "qg", Cost: 10}}},
			"qg": {"vm": {{From: "qg", To: "vm", Cost: 10}}, "mb": {{From: "qg", To: "mb", Cost: 10}}},
			"mb": {"qg": {{From: "mb", To: "qg", Cost: 10, LegMTU: 1280}}},
		},
	}
	g.normaliseUndirectedLegMTU()
	if got := dijkstra(g, "vm")["mb"].PathMTU; got != 1280 {
		t.Fatalf("vm->mb path MTU = %d, want 1280", got)
	}
}
