package config

import (
	"testing"
	"time"
)

func TestHealthSmoothingAndTolerance(t *testing.T) {
	a := &Proxy{Name: "a", Type: ProxySOCKS5, Server: "127.0.0.1", Port: 1}
	b := &Proxy{Name: "b", Type: ProxySOCKS5, Server: "127.0.0.1", Port: 2}
	tolerance := 50
	g := &ProxyGroup{
		Name:                 "g-quality",
		Type:                 GroupBest,
		ManualProxies:        []string{"a", "b"},
		HealthCheckTolerance: &tolerance,
		ResolveProxy: func(name string) *Proxy {
			switch name {
			case "a":
				return a
			case "b":
				return b
			}
			return nil
		},
	}
	if err := g.Init(); err != nil {
		t.Fatal(err)
	}

	g.SetHealthObserved("a", true, 100*time.Millisecond, "http")
	g.SetHealthObserved("b", true, 120*time.Millisecond, "http")
	if p := g.Next(); p == nil || p.Name != "a" {
		t.Fatalf("expected a as best, got %v", p)
	}

	// b is faster by 10ms only; tolerance 50ms must keep a.
	g.SetHealthObserved("b", true, 90*time.Millisecond, "http")
	if p := g.Next(); p == nil || p.Name != "a" {
		t.Fatalf("tolerance should keep a, got %v", p)
	}

	// Sustained improvement beyond tolerance switches to b.
	for i := 0; i < 6; i++ {
		g.SetHealthObserved("b", true, 20*time.Millisecond, "http")
	}
	if p := g.Next(); p == nil || p.Name != "b" {
		t.Fatalf("expected switch to b after sustained improvement, got %v", p)
	}

	info := g.GetHealthInfo("b")
	if info.SmoothLatency <= 0 || info.SuccessRate <= 0 {
		t.Fatalf("expected quality metrics, got %+v", info)
	}
	if info.CheckMode != "http" {
		t.Fatalf("check mode = %q, want http", info.CheckMode)
	}
}

func TestSummarizeHealth(t *testing.T) {
	if alive, _, checked := SummarizeHealth(nil); alive || checked {
		t.Fatal("empty snapshot must be unchecked")
	}
	now := time.Now()
	snap := map[string]HealthInfo{
		"unchecked": {Alive: false},
		"ok":        {Alive: true, SmoothLatency: 30 * time.Millisecond, LastCheck: now},
		"dead":      {Alive: false, LastCheck: now},
	}
	alive, latency, checked := SummarizeHealth(snap)
	if !checked || !alive || latency != 30*time.Millisecond {
		t.Fatalf("summary = alive:%v latency:%v checked:%v", alive, latency, checked)
	}
	delete(snap, "ok")
	alive, _, checked = SummarizeHealth(snap)
	if !checked || alive {
		t.Fatalf("all inner members dead: alive=%v checked=%v", alive, checked)
	}
}

func TestFallbackPriorityFailover(t *testing.T) {
	a := &Proxy{Name: "primary", Type: ProxySOCKS5, Server: "127.0.0.1", Port: 1}
	b := &Proxy{Name: "backup", Type: ProxySOCKS5, Server: "127.0.0.1", Port: 2}
	g := &ProxyGroup{
		Name:          "g-fallback",
		Type:          GroupFallback,
		ManualProxies: []string{"primary", "backup"},
		ResolveProxy: func(name string) *Proxy {
			switch name {
			case "primary":
				return a
			case "backup":
				return b
			}
			return nil
		},
	}
	if err := g.Init(); err != nil {
		t.Fatal(err)
	}
	// Cold start: no health data, primary wins.
	if p := g.Next(); p == nil || p.Name != "primary" {
		t.Fatalf("cold start expected primary, got %v", p)
	}
	// One failed probe demotes primary immediately (standard fallback).
	g.SetHealthObserved("primary", false, 0, "http", "probe failed")
	if p := g.Next(); p == nil || p.Name != "backup" {
		t.Fatalf("expected backup after primary failure, got %v", p)
	}
	// One success restores primary (priority order).
	g.SetHealthObserved("primary", true, 80*time.Millisecond, "http")
	if p := g.Next(); p == nil || p.Name != "primary" {
		t.Fatalf("expected primary restored, got %v", p)
	}
	// All dead yields zero member so the caller can fall through.
	g.SetHealthObserved("primary", false, 0, "http", "probe failed")
	g.SetHealthObserved("backup", false, 0, "http", "probe failed")
	if p := g.Next(); p != nil {
		t.Fatalf("all dead should yield nil, got %v", p)
	}
}
