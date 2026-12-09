package mesh

import (
	"math"
	"testing"
	"time"
)

// TestNewPeerQualityPrior verifies A1: a fresh tracker carries the unprobed
// prior (100ms, loss 0) as a virtual first sample, so cost math never sees
// a zero sentinel.
func TestNewPeerQualityPrior(t *testing.T) {
	q := NewPeerQuality()
	srtt, loss, jitter := q.Stats()
	if srtt != defaultAckRTT {
		t.Fatalf("srtt = %v, want %v", srtt, defaultAckRTT)
	}
	if loss != 0 || jitter != 0 {
		t.Fatalf("loss=%v jitter=%v, want 0/0", loss, jitter)
	}
	if _, _, valid := q.DisplayStats(); valid {
		t.Fatal("unprobed prior must not be exposed as measured display quality")
	}
	if _, _, _, conf := q.StatsWithConfidence(); math.Abs(conf-0.1) > 1e-6 {
		t.Fatalf("confidence = %v, want 0.1 (1 sample / 10)", conf)
	}
	if q.IsStale(time.Minute) {
		t.Fatal("fresh tracker reported stale")
	}
}

// TestConfidenceDecayCurve verifies A2: confidence = min(1, n/10) · exp(-age minutes).
func TestConfidenceDecayCurve(t *testing.T) {
	q := NewPeerQuality()

	// Fresh: sampleFactor=0.1, timeFactor≈1 → ~0.1
	if _, _, _, conf := q.StatsWithConfidence(); conf > 0.11 {
		t.Fatalf("fresh confidence = %v, want ~0.1", conf)
	}

	// 10+ samples → sampleFactor saturates at 1
	q.UpdateACKStats(50*time.Millisecond, 0, 0, 10)
	if _, _, _, conf := q.StatsWithConfidence(); conf > 1.0 || conf < 0.99 {
		t.Fatalf("confidence with 10 fresh samples = %v, want ~1.0", conf)
	}

	// Age the data 1 minute → timeFactor = e^-1 ≈ 0.368
	q.mu.Lock()
	q.ackUpdated = time.Now().Add(-time.Minute)
	q.mu.Unlock()
	_, _, _, conf := q.StatsWithConfidence()
	want := math.Exp(-1)
	if math.Abs(conf-want) > 0.02 {
		t.Fatalf("confidence after 1min age = %v, want ~%v", conf, want)
	}

	// 5 minutes → e^-5 ≈ 0.0067
	q.mu.Lock()
	q.ackUpdated = time.Now().Add(-5 * time.Minute)
	q.mu.Unlock()
	if _, _, _, conf = q.StatsWithConfidence(); conf > 0.02 {
		t.Fatalf("confidence after 5min age = %v, want <0.02", conf)
	}
}

// TestResetRestoresPrior verifies Reset returns to the A1 prior state.
func TestResetRestoresPrior(t *testing.T) {
	q := NewPeerQuality()
	q.UpdateACKStats(10*time.Millisecond, 0.5, 3*time.Millisecond, 99)
	q.Reset()
	srtt, loss, _ := q.Stats()
	if srtt != defaultAckRTT || loss != 0 {
		t.Fatalf("after Reset srtt=%v loss=%v, want prior %v/0", srtt, loss, defaultAckRTT)
	}
	if _, _, valid := q.DisplayStats(); valid {
		t.Fatal("Reset must clear measured display validity")
	}
	if _, _, _, conf := q.StatsWithConfidence(); math.Abs(conf-0.1) > 0.01 {
		t.Fatalf("after Reset confidence = %v, want ~0.1", conf)
	}
}

func TestDisplayStatsRequiresMeasurement(t *testing.T) {
	q := NewPeerQuality()
	q.UpdateACKStats(25*time.Millisecond, 0, 0, 20)
	srtt, loss, valid := q.DisplayStats()
	if !valid || srtt != 25*time.Millisecond || loss != 0 {
		t.Fatalf("DisplayStats = %v/%v/%v, want measured 25ms/0/true", srtt, loss, valid)
	}
	q.UpdateACKStats(0, 0.2, 0, 20)
	if _, _, valid := q.DisplayStats(); valid {
		t.Fatal("RTT-less input must not be display-valid")
	}
}

// TestLinkCostFormula verifies the Phase B cost: lossEff composes ping loss
// and egress drop; sojourn adds to SRTT; confidence divides.
func TestLinkCostFormula(t *testing.T) {
	// Base: srtt=100, no loss, full confidence → 100
	if c := linkCost(100, 0, 0, 0, 0, 1.0); c != 100 {
		t.Fatalf("linkCost base = %v, want 100", c)
	}
	// 50% ping loss → denom = 0.5 → 200
	if c := linkCost(100, 0.5, 0, 0, 0, 1.0); c != 200 {
		t.Fatalf("linkCost 50%% loss = %v, want 200", c)
	}
	// Loss so high the denom would underflow → clamps to 0.01 → 10000
	if c := linkCost(100, 0.999, 0, 0, 0, 1.0); c != 10000 {
		t.Fatalf("linkCost 99.9%% loss = %v, want 10000", c)
	}
	// 10% ping loss + 10% drop → lossEff=0.19, denom=0.81
	if c := linkCost(100, 0.1, 0, 0.1, 0, 1.0); math.Abs(c-100/0.81) > 1e-9 {
		t.Fatalf("linkCost composed loss = %v, want %v", c, 100/0.81)
	}
	// 10% carrier retransmission composes into the loss term too.
	if c := linkCost(100, 0, 0.1, 0, 0, 1.0); math.Abs(c-100/0.9) > 1e-9 {
		t.Fatalf("linkCost retrans = %v, want %v", c, 100/0.9)
	}
	// Sojourn adds to numerator
	if c := linkCost(100, 0, 0, 0, 20, 1.0); c != 120 {
		t.Fatalf("linkCost with sojourn = %v, want 120", c)
	}
	// Confidence 0.1 → 10×
	if c := linkCost(100, 0, 0, 0, 0, 0.1); c != 1000 {
		t.Fatalf("linkCost conf=0.1 = %v, want 1000", c)
	}
	// Confidence <=0 clamps to 0.01, never div-by-zero
	if c := linkCost(100, 0, 0, 0, 0, 0); c != 10000 {
		t.Fatalf("linkCost conf=0 = %v, want 10000", c)
	}
}
