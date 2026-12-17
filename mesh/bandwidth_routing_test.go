package mesh

import "testing"

// Bandwidth-aware Dijkstra: higher bandwidth paths must be preferred even
// when their raw latency is higher. Unknown capacity (0) must not be penalized.
func TestDijkstraBandwidthAware(t *testing.T) {
	// Topology: source can reach target via two paths:
	//   direct: cost 10, capacity 100KB/s (slow trojan link)
	//   via relay: cost 20 + 30 = 50, capacity 1000KB/s (fast P2P link)
	// Without bandwidth awareness, direct wins (cost 10 < 50).
	// With bandwidth awareness, relay wins (higher capacity).
	g := &TopologyGraph{
		Nodes: map[string]bool{"src": true, "relay": true, "target": true},
		Edges: map[string]map[string][]*LinkQualityInfo{
			"src": {
				"target": {{Cost: 10, CapacityBps: 100 * 1024}}, // direct, slow
				"relay":  {{Cost: 20, CapacityBps: 500 * 1024}}, // to relay, medium
			},
			"relay": {
				"target": {{Cost: 30, CapacityBps: 1000 * 1024}}, // relay to target, fast
			},
		},
	}

	result := dijkstra(g, "src")

	// With bandwidth awareness, the relay path should win because its
	// effective cost is lower: 20 * (1000/500) + 30 * (1000/1000) = 40 + 30 = 70
	// vs direct: 10 * (1000/100) = 100
	if got := result["target"].NextHop; got != "relay" {
		t.Fatalf("next hop = %s, want relay (bandwidth-aware selection)", got)
	}

	// The path capacity should be the minimum along the relay path (500KB/s).
	if got := result["target"].CapacityBps; got != 500*1024 {
		t.Fatalf("path capacity = %d, want %d", got, 500*1024)
	}
}

// When capacities are unknown (0), latency must dominate as before.
func TestDijkstraUnknownCapacityUsesLatency(t *testing.T) {
	g := &TopologyGraph{
		Nodes: map[string]bool{"src": true, "relay": true, "target": true},
		Edges: map[string]map[string][]*LinkQualityInfo{
			"src": {
				"target": {{Cost: 10, CapacityBps: 0}}, // direct, unknown capacity
				"relay":  {{Cost: 20, CapacityBps: 0}}, // to relay, unknown
			},
			"relay": {
				"target": {{Cost: 30, CapacityBps: 0}}, // relay to target, unknown
			},
		},
	}

	result := dijkstra(g, "src")

	// Direct path (cost 10) should win over relay (cost 20+30=50).
	if got := result["target"].NextHop; got != "target" {
		t.Fatalf("next hop = %s, want target (latency dominates when capacity unknown)", got)
	}
}

// When one path has known capacity and another has unknown, the known one
// should be preferred if its effective cost is lower.
func TestDijkstraKnownVsUnknownCapacity(t *testing.T) {
	g := &TopologyGraph{
		Nodes: map[string]bool{"src": true, "relay": true, "target": true},
		Edges: map[string]map[string][]*LinkQualityInfo{
			"src": {
				"target": {{Cost: 10, CapacityBps: 100 * 1024}}, // direct, slow but known
				"relay":  {{Cost: 20, CapacityBps: 0}},          // to relay, unknown
			},
			"relay": {
				"target": {{Cost: 30, CapacityBps: 1000 * 1024}}, // relay to target, fast
			},
		},
	}

	result := dijkstra(g, "src")

	// Relay path: 20 * (1000/1000) + 30 * (1000/1000) = 20 + 30 = 50
	// Direct path: 10 * (1000/100) = 100
	// Relay wins because its effective cost is lower.
	if got := result["target"].NextHop; got != "relay" {
		t.Fatalf("next hop = %s, want relay (known high capacity beats unknown)", got)
	}
}

// When capacities are similar, latency should dominate.
func TestDijkstraSimilarCapacityUsesLatency(t *testing.T) {
	g := &TopologyGraph{
		Nodes: map[string]bool{"src": true, "relay": true, "target": true},
		Edges: map[string]map[string][]*LinkQualityInfo{
			"src": {
				"target": {{Cost: 10, CapacityBps: 500 * 1024}}, // direct, same capacity
				"relay":  {{Cost: 20, CapacityBps: 500 * 1024}}, // to relay, same capacity
			},
			"relay": {
				"target": {{Cost: 30, CapacityBps: 500 * 1024}}, // relay to target, same capacity
			},
		},
	}

	result := dijkstra(g, "src")

	// Direct path (cost 10) should win because capacities are equal.
	if got := result["target"].NextHop; got != "target" {
		t.Fatalf("next hop = %s, want target (latency dominates when capacities similar)", got)
	}
}
