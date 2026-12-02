package p2p

import (
	"sync"
	"testing"
	"time"

	"phaethon/frame"
)

// captureLegTransport records the last frame handed to the underlying (TCP)
// carrier, so tests can inspect what the leg would emit on the fallback path.
type captureLegTransport struct {
	stubLegTransport
	mu      sync.Mutex
	gotType byte
	got     []byte
	sent    int
}

func (c *captureLegTransport) Send(frameType byte, payload []byte, isControl bool) error {
	c.mu.Lock()
	c.gotType = frameType
	c.got = append([]byte(nil), payload...)
	c.sent++
	c.mu.Unlock()
	return nil
}

func (c *captureLegTransport) last() (byte, []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gotType, c.got
}

// A FramePathProbe is padded so the sealed datagram is exactly `candidate` on
// the wire: candidate − 28 (outer IP+UDP) − 3 (frame header) − cipher overhead.
func TestSendPathProbeSizing(t *testing.T) {
	cases := []struct {
		name      string
		secret    string
		candidate uint16
		wantLen   int
	}{
		{"plaintext", "", 1400, 1400 - 28 - frame.FrameHeaderSize},
		{"encrypted", "leg-secret", 1400, 1400 - 28 - frame.FrameHeaderSize - 40},
		{"small", "", 1240, 1240 - 28 - frame.FrameHeaderSize},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := &captureLegTransport{}
			tr := newUDPLegTransport(base, true, tc.secret, nil, 1400)
			defer tr.Close()

			tr.sendPathProbe(42, tc.candidate)
			ft, payload := base.last()
			if ft != frame.FramePathProbe {
				t.Fatalf("frame type = 0x%02x, want FramePathProbe", ft)
			}
			if len(payload) != tc.wantLen {
				t.Fatalf("probe payload len = %d, want %d", len(payload), tc.wantLen)
			}
			seq, cand, ok := frame.ParsePathProbe(payload)
			if !ok || seq != 42 || cand != tc.candidate {
				t.Fatalf("decoded probe = (seq=%d cand=%d ok=%v)", seq, cand, ok)
			}
		})
	}
}

// The receiver echoes seq+size so the sender can confirm that size arrived.
func TestHandlePathProbeRepliesAck(t *testing.T) {
	base := &captureLegTransport{}
	tr := newUDPLegTransport(base, true, "", nil, 1400)
	defer tr.Close()

	tr.handlePathProbe(7, 1300)
	ft, payload := base.last()
	if ft != frame.FramePathProbeAck {
		t.Fatalf("frame type = 0x%02x, want FramePathProbeAck", ft)
	}
	seq, cand, ok := frame.ParsePathProbeAck(payload)
	if !ok || seq != 7 || cand != 1300 {
		t.Fatalf("decoded ack = (seq=%d cand=%d ok=%v)", seq, cand, ok)
	}
}

// Confirmed PMTU stays 0 (no constraint) until the capability gate enables
// probing — the safe mixed-run default.
func TestConfirmedPMTUInactiveByDefault(t *testing.T) {
	tr := newUDPLegTransport(&stubLegTransport{}, true, "", nil, 1400)
	defer tr.Close()

	if got := tr.ConfirmedPMTU(); got != 0 {
		t.Fatalf("confirmed PMTU before probing = %d, want 0", got)
	}
}

// Probing may be enabled while data still rides the TCP carrier. The probe
// baseline describes a UDP datagram budget that does not exist yet, so the
// reported value must stay 0 (unconstrained) — otherwise every mesh path is
// pinned to 1200 and the transit fast path falls back to netstack.
func TestConfirmedPMTUUnconstrainedOnTCPCarrier(t *testing.T) {
	tr := newUDPLegTransport(&stubLegTransport{}, true, "", nil, 1400)
	defer tr.Close()

	tr.SetPMTUProbeGate(func() bool { return true })
	tr.tickProber(time.Now())

	if got := tr.ConfirmedPMTU(); got != 0 {
		t.Fatalf("confirmed PMTU while data rides TCP = %d, want 0", got)
	}
}

// Once the leg carries data over UDP, the conservative baseline constrains the
// datagram size until a probe confirms a larger value.
func TestConfirmedPMTUAppliedWhenDataOnUDP(t *testing.T) {
	tr := newUDPLegTransport(&stubLegTransport{}, true, "", nil, 1400)
	defer tr.Close()

	tr.fsmMu.Lock()
	tr.fsm.peerPort = 5000
	tr.fsm.phase = udpLegActive
	tr.fsmMu.Unlock()

	tr.SetPMTUProbeGate(func() bool { return true })
	tr.tickProber(time.Now())

	if got := tr.ConfirmedPMTU(); got != pmtuBaseline {
		t.Fatalf("confirmed PMTU on active UDP leg = %d, want %d", got, pmtuBaseline)
	}
}
