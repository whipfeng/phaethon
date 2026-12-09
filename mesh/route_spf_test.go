package mesh

import (
	"testing"
	"time"
)

// The 2026-12-09 qg/qgw incident: per-node next-hop hysteresis let qg keep qgw
// as its next hop for vm while qgw kept qg, a stable two-node forwarding loop.
// Routing is now pure SPF over the flooded graph, so following any node's next
// hops must terminate.
func TestSPFNoMutualNextHopLoop(t *testing.T) {
	// Asymmetric measured costs mirroring the incident (millisecond scale):
	// qg→qgw is cheaper than qgw→qg, and each node's direct view of ylaio
	// differs from what the other sees through the shared edge.
	g := &TopologyGraph{
		Nodes: map[string]bool{"qg": true, "qgw": true, "ylaio": true, "vm": true},
		Edges: map[string]map[string][]*LinkQualityInfo{
			"qg":    {"qgw": {{Cost: 1}}, "ylaio": {{Cost: 22}}},
			"qgw":   {"qg": {{Cost: 1}}, "ylaio": {{Cost: 25}}},
			"ylaio": {"qg": {{Cost: 36}}, "qgw": {{Cost: 46}}, "vm": {{Cost: 24}}},
			"vm":    {"ylaio": {{Cost: 24}}},
		},
	}

	all := make(map[string]map[string]dijkstraResult, len(g.Nodes))
	for src := range g.Nodes {
		all[src] = dijkstra(g, src)
	}

	// Every node must reach vm through ylaio, never through each other.
	if got := all["qg"]["vm"].NextHop; got != "ylaio" {
		t.Fatalf("qg next hop for vm = %s, want ylaio", got)
	}
	if got := all["qgw"]["vm"].NextHop; got != "ylaio" {
		t.Fatalf("qgw next hop for vm = %s, want ylaio", got)
	}

	// Loop freedom for every (source, target) pair.
	for src := range g.Nodes {
		for target := range g.Nodes {
			if src == target {
				continue
			}
			visited := map[string]bool{src: true}
			cur := src
			for i := 0; i <= len(g.Nodes); i++ {
				if cur == target {
					break
				}
				next, ok := all[cur][target]
				if !ok {
					break // unreachable, not a loop
				}
				if visited[next.NextHop] {
					t.Fatalf("forwarding loop %s -> %s at %s (target %s)", src, next.NextHop, cur, target)
				}
				visited[next.NextHop] = true
				cur = next.NextHop
			}
		}
	}
}

// nicTestSender is a PeerSender stub that can expose a LinkNIC, needed for the
// local-edge branch of buildTopologyGraph.
type nicTestSender struct {
	nodeID string
	nic    *LinkNIC
}

func (s *nicTestSender) Send([]byte) error         { return nil }
func (s *nicTestSender) SendGossip([]byte)         {}
func (s *nicTestSender) SendGossipPull([]byte)     {}
func (s *nicTestSender) SendLinkSignal([]byte)     {}
func (s *nicTestSender) SupportsIdentity() bool    { return false }
func (s *nicTestSender) GossipFields() (bool, int) { return false, 0 }
func (s *nicTestSender) MeshCapable() bool         { return false }
func (s *nicTestSender) GetNodeID() string         { return s.nodeID }
func (s *nicTestSender) GetProxyName() string      { return s.nodeID }
func (s *nicTestSender) GetLocalSeq() uint16       { return 1 }
func (s *nicTestSender) GetRemoteSeq() uint16      { return 2 }
func (s *nicTestSender) GetFriendlyName() string   { return s.nodeID }
func (s *nicTestSender) HasProxy() bool            { return true }
func (s *nicTestSender) GetLegMTU() uint16         { return 0 }
func (s *nicTestSender) GetConfirmedPMTU() uint16  { return 0 }
func (s *nicTestSender) GetLinkNIC() *LinkNIC      { return s.nic }
func (s *nicTestSender) LaneAckFields() (bool, bool, bool, []GossipLaneRx, int) {
	return false, false, false, nil, 0
}

// Local edge cost must equal the value this origin floods, otherwise the node
// computes SPF on a different graph than its peers.
func TestLocalEdgeCostEqualsAdvertised(t *testing.T) {
	m := g1Manager(t)
	sender := &nicTestSender{nodeID: "peer"}
	sender.nic = NewLinkNIC(7, sender, "peer", nil)

	q := m.qualityTracker.Get("peer", 1)
	q.UpdateACKStats(100*time.Millisecond, 0, 0, 20)

	g := m.buildTopologyGraph([]*PeerInfo{{Sender: sender}}, nil)
	links := g.Edges["self"]["peer"]
	if len(links) != 1 {
		t.Fatalf("local edges = %d, want 1", len(links))
	}

	raw, hasData := linkCostForPeer(m, sender)
	if !hasData {
		t.Fatal("expected measured quality data")
	}
	want := float64(q.AdvertisedCost(raw, hasData))
	if want == 0 {
		want = 1000
	}
	if links[0].Cost != want {
		t.Fatalf("local edge cost = %v, want advertised %v", links[0].Cost, want)
	}

	own := m.buildOwnLSA([]*PeerInfo{{Sender: sender}}, nil, nil)
	if got := float64(own.Neighbors[0].Links[0].Cost); got != want {
		t.Fatalf("own LSA cost = %v, local edge = %v (must be identical)", got, want)
	}
}
