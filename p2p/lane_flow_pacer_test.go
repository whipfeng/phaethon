package p2p

import (
	"testing"
	"time"
)

// pacerSim feeds a laneFlow with one rate window per step: the sender offers
// txBytes and the peer reports rxBytes newly delivered.
type pacerSim struct {
	f  laneFlow
	at time.Time
	tx uint64
	rx uint64
}

func newPacerSim() *pacerSim {
	s := &pacerSim{at: time.Unix(1700010000, 0)}
	s.f.onAck(0, s.at) // seed the rate window
	return s
}

func (s *pacerSim) step(txBytes, rxBytes uint64) {
	s.at = s.at.Add(laneRateWindow)
	if txBytes > 0 {
		s.tx += txBytes
		s.f.tx.Store(s.tx)
	}
	s.rx += rxBytes
	s.f.onAck(s.rx, s.at)
}

const (
	simFull  = uint64(800 << 10) // offered/delivered per 200ms = 4MiB/s
	simSmall = uint64(2 << 10)   // 10KiB/s app-limited trickle
)

// App-limited traffic (small keepalives/API exchanges) must not enter the pace
// window: a few hundred tiny non-zero samples used to drag paceRate down to
// the pacer floor and lock the bulk path at ~100KB/s.
func TestLaneFlowPaceIgnoresAppLimitedSamples(t *testing.T) {
	s := newPacerSim()
	for i := 0; i < 3; i++ {
		s.step(simFull, simFull)
	}
	high := float64(simFull) * 5
	if got := s.f.paceRateLocked(s.at); got != high {
		t.Fatalf("paceRate after saturated samples = %v, want %v", got, high)
	}

	// 30 app-limited windows (6s) — paceRate must keep the last valid peak.
	for i := 0; i < 30; i++ {
		s.step(simSmall, simSmall)
	}
	if got := s.f.paceRateLocked(s.at); got != high {
		t.Fatalf("app-limited samples polluted paceRate: %v, want %v", got, high)
	}
	if got := s.f.paceTarget; got != high {
		t.Fatalf("paceTarget = %v, want %v", got, high)
	}
}

// An ack interval that spans an idle gap must restart the baseline instead of
// dividing a small rx delta by the idle-inflated dt.
func TestLaneFlowPaceIgnoresIdleGapSample(t *testing.T) {
	f := &laneFlow{}
	at := time.Unix(1700011000, 0)
	f.onAck(0, at)

	// 10s idle, then a tiny tx/rx delta arrives with the next ack.
	at = at.Add(10 * time.Second)
	f.tx.Store(simSmall)
	f.onAck(simSmall, at)
	if got := f.paceRateLocked(at); got != 0 {
		t.Fatalf("idle-gap ack produced paceRate %v, want parked (0)", got)
	}

	// One more window of real bulk traffic establishes the rate.
	at = at.Add(laneRateWindow)
	f.tx.Add(simFull)
	f.onAck(simSmall+simFull, at)
	if got, want := f.paceTarget, float64(simFull)*5; got != want {
		t.Fatalf("paceTarget after bulk resume = %v, want %v", got, want)
	}
}

// A genuine capacity drop (sender saturated, delivered bytes lower) must
// converge to the new lower windowed max once the old peaks expire by TTL.
func TestLaneFlowPaceFollowsCapacityDrop(t *testing.T) {
	s := newPacerSim()
	for i := 0; i < 3; i++ {
		s.step(simFull, simFull)
	}
	if got, want := s.f.paceTarget, float64(simFull)*5; got != want {
		t.Fatalf("paceTarget = %v, want %v", got, want)
	}

	const dropped = uint64(200 << 10) // delivered 1MiB/s, offered still 4MiB/s
	for i := 0; i < 15; i++ {         // 3s > lanePaceSampleTTL (2s)
		s.step(simFull, dropped)
	}
	wantLow := float64(dropped) * 5
	if got := s.f.paceTarget; got > wantLow*1.05 || got < wantLow*0.95 {
		t.Fatalf("paceTarget did not follow capacity drop: %v, want ~%v", got, wantLow)
	}
}

// A pace target dragged low by a transient dip must be able to probe upward
// again: when the path offers more than the paced rate, the +25% probe raises
// the windowed max instead of pacing itself into a permanent plateau.
func TestLaneFlowPaceProbesUpwardAfterLock(t *testing.T) {
	s := newPacerSim()
	const low = uint64(80 << 10) // 400KiB/s (>= laneRateMinOffer when unseeded)
	for i := 0; i < 3; i++ {
		s.step(low, low)
	}
	lowRate := float64(low) * 5
	if got := s.f.paceTarget; got != lowRate {
		t.Fatalf("paceTarget = %v, want %v", got, lowRate)
	}

	// The path can now carry 1MiB/s. The sender is paced: each window it sends
	// at the current effective rate (probe gain included); all of it arrives.
	const capBps = float64(1 << 20)
	for i := 0; i < 120; i++ {
		eff := s.f.paceRateLocked(s.at.Add(laneRateWindow / 2))
		if eff <= 0 {
			eff = lowRate
		}
		send := uint64(eff * laneRateWindow.Seconds())
		if max := uint64(capBps * laneRateWindow.Seconds()); send > max {
			send = max
		}
		s.step(send, send)
	}
	if got := s.f.paceTarget; got <= lowRate*1.5 {
		t.Fatalf("paceTarget stayed locked: %v (started at %v)", got, lowRate)
	}
}
