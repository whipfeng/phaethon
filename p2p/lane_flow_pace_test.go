package p2p

import (
	"testing"
	"time"
)

// paceRate is the windowed max of delivered-rate samples: it must hold the
// high sample while it is still inside the window and drop once it ages out.
func TestLaneFlowPaceRateWindowedMax(t *testing.T) {
	f := &laneFlow{}
	base := time.Unix(1700000000, 0)
	at := base
	tx, rx := uint64(0), uint64(0)

	f.onAck(rx, at) // seeds the rate window
	sample := func(sent, delivered uint64) {
		at = at.Add(laneRateWindow)
		tx += sent
		rx += delivered
		f.tx.Store(tx)
		f.onAck(rx, at)
	}

	const fast, slow = uint64(800 << 10), uint64(200 << 10) // 4MB/s, 1MB/s
	for i := 0; i < 3; i++ {
		sample(fast, fast)
	}
	if got := f.snapshot().paceRate; got != float64(fast)*5 {
		t.Fatalf("paceRate after fast samples = %v, want %v", got, float64(fast)*5)
	}

	// A few slow samples stay masked by the fast ones still in the window.
	// Sending stays saturated (offered fast), only delivery dropped.
	for i := 0; i < 5; i++ {
		sample(fast, slow)
	}
	if got := f.snapshot().paceRate; got != float64(fast)*5 {
		t.Fatalf("paceRate dropped before the window aged out: %v", got)
	}

	// After the fast samples expire (TTL), only the slow rate remains.
	for i := 0; i < lanePaceRateSamples; i++ {
		sample(fast, slow)
	}
	if got := f.snapshot().paceRate; got != float64(slow)*5 {
		t.Fatalf("paceRate = %v after window drained, want %v", got, float64(slow)*5)
	}
}

// The UDP leg reports its rx under the reserved lane ID; that ack must fold
// into legFlow, not into the primary flow or a dynamic lane.
func TestStripeLegAckRoutesToLegFlow(t *testing.T) {
	st := &stripeTransport{closed: make(chan struct{})}
	const rx = uint64(4096)
	st.legFlow.tx.Store(rx)

	st.handleLaneAck(encodeLaneAck([]laneAckEntry{{laneID: laneIDUDPLeg, rx: rx}}))

	if got := st.legFlow.snapshot(); !got.gated || got.tx != int64(rx) {
		t.Fatalf("legFlow not folded: gated=%v tx=%d", got.gated, got.tx)
	}
	if got := st.primaryFlow.snapshot(); got.gated {
		t.Fatal("leg ack leaked into the primary flow")
	}

	// Deliveries under the reserved ID also drive the leg pacer.
	pacedStripe := &stripeTransport{closed: make(chan struct{})}
	var paced float64
	pacedStripe.cfg.onLegPace = func(r float64) { paced = r }
	base := time.Unix(1700002000, 0)
	pacedStripe.legFlow.onAck(0, base)
	pacedStripe.legFlow.tx.Store(1 << 20)
	pacedStripe.legFlow.onAck(1<<20, base.Add(laneRateWindow))
	pacedStripe.updateLanePacers()
	if want := float64(1<<20) * 5; paced != want {
		t.Fatalf("pacer rate = %v, want %v", paced, want)
	}

	// Switch off parks the pacer.
	prev := LanePacingEnabled()
	SetLanePacingEnabled(false)
	defer SetLanePacingEnabled(prev)
	pacedStripe.updateLanePacers()
	if paced != 0 {
		t.Fatalf("pacer rate = %v with pacing off, want 0", paced)
	}
}

// Our receiver-side leg meter must be reported to the peer in every LaneAck.
func TestStripeLaneAckCarriesLegRx(t *testing.T) {
	st := &stripeTransport{closed: make(chan struct{})}
	var payload []byte
	st.cfg.sendControl = func(_ byte, d []byte) error {
		payload = append([]byte(nil), d...)
		return nil
	}
	st.legFlow.onRecv(8192)
	st.sendLaneAcks()

	for _, e := range decodeLaneAck(payload) {
		if e.laneID == laneIDUDPLeg {
			if e.rx != 8192 {
				t.Fatalf("leg ack rx = %d, want 8192", e.rx)
			}
			return
		}
	}
	t.Fatalf("lane ack missing reserved leg entry: %d entries", len(decodeLaneAck(payload)))
}

// The leg meter is a one-shot install; nil callbacks are ignored.
func TestUDPLegMeterHooks(t *testing.T) {
	var tx, rx int
	tr := &udpLegTransport{}
	tr.SetLegMeter(func(n int) { tx += n }, func(n int) { rx += n })
	tr.meterTx(1200)
	tr.meterRx(900)
	if tx != 1200 || rx != 900 {
		t.Fatalf("meter hooks tx=%d rx=%d, want 1200/900", tx, rx)
	}

	empty := &udpLegTransport{}
	empty.SetLegMeter(nil, nil)
	empty.meterTx(1) // must not panic
}

// Zero-delivery intervals (app-limited or ACK-stalled) must not enter the
// delivery-rate window: doing so walks the leg pacer down to a few KB/s and it
// stays there after delivery resumes. Only intervals with rx advancement are
// capacity samples.
func TestLaneFlowRateIgnoresZeroDeliveryIntervals(t *testing.T) {
	f := &laneFlow{}
	base := time.Unix(1700003000, 0)
	at := base

	f.tx.Store(4 << 20)
	f.onAck(0, at) // seed
	at = at.Add(laneRateWindow)
	f.tx.Add(1 << 20)
	f.onAck(1<<20, at) // 1MiB / 200ms = 4MiB/s
	want := float64(1<<20) * 5
	if got := f.snapshot().paceRate; got != want {
		t.Fatalf("paceRate = %v, want %v", got, want)
	}

	// ACKs keep arriving but the peer's delivery does not advance for 3s.
	for i := 0; i < 15; i++ {
		at = at.Add(laneRateWindow)
		f.onAck(1<<20, at)
	}
	if got := f.snapshot().paceRate; got != want {
		t.Fatalf("paceRate collapsed on zero-delivery intervals: %v -> %v", want, got)
	}
	if got := f.snapshot().rate; got < want/2 {
		t.Fatalf("rate collapsed on zero-delivery intervals: %v, want ~%v", got, want)
	}

	// Delivery resumes: a saturated positive sample is folded again.
	at = at.Add(laneRateWindow)
	f.tx.Add(1 << 20)
	f.onAck(1<<20+(200<<10), at)
	if got := f.snapshot().rate; got <= 0 || got > want {
		t.Fatalf("rate after resume = %v, want a positive value <= %v", got, want)
	}
}
