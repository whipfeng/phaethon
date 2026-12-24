package config

import "testing"

func TestHealthLastErrorRecordedAndCleared(t *testing.T) {
	g := &ProxyGroup{Name: "g-last-error"}
	key := GroupMember{Name: "node1"}.HealthKey()

	g.SetHealthImmediate(key, false, 0, "dial tcp: connection refused")
	if got := g.GetHealthInfo(key); got.LastError != "dial tcp: connection refused" {
		t.Fatalf("expected lastError recorded, got %q", got.LastError)
	}

	g.SetHealthImmediate(key, true, 12, "")
	if got := g.GetHealthInfo(key); got.LastError != "" {
		t.Fatalf("expected lastError cleared on success, got %q", got.LastError)
	}

	g.SetHealth(key, false, 0, "unexpected version 72")
	if got := g.GetHealthInfo(key); got.LastError != "unexpected version 72" {
		t.Fatalf("expected SetHealth to record lastError, got %q", got.LastError)
	}
	g.SetHealth(key, true, 5)
	if got := g.GetHealthInfo(key); got.LastError != "" {
		t.Fatalf("expected SetHealth to clear lastError on success, got %q", got.LastError)
	}
}
