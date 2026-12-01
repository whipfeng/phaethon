package frame

import (
	"bytes"
	"testing"
)

func TestPathProbeRoundTrip(t *testing.T) {
	cases := []struct {
		name      string
		seq       uint32
		candidate uint16
		total     int
	}{
		{"minimal", 1, 1200, PathProbeHeaderSize},
		{"padded", 0xDEADBEEF, 1400, 1200},
		{"huge seq", 0xFFFFFFFF, 1500, 64},
		{"below header", 7, 1300, 2}, // clamped up to header size
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := EncodePathProbe(tc.seq, tc.candidate, tc.total)
			want := tc.total
			if want < PathProbeHeaderSize {
				want = PathProbeHeaderSize
			}
			if len(buf) != want {
				t.Fatalf("payload len = %d, want %d", len(buf), want)
			}
			// Padding must be zero so the datagram size is deterministic.
			for i := PathProbeHeaderSize; i < len(buf); i++ {
				if buf[i] != 0 {
					t.Fatalf("padding byte %d = %d, want 0", i, buf[i])
				}
			}
			seq, cand, ok := ParsePathProbe(buf)
			if !ok {
				t.Fatalf("ParsePathProbe returned !ok")
			}
			if seq != tc.seq || cand != tc.candidate {
				t.Fatalf("got seq=%d cand=%d, want seq=%d cand=%d", seq, cand, tc.seq, tc.candidate)
			}
		})
	}
}

func TestParsePathProbeRejectsShort(t *testing.T) {
	for _, n := range []int{0, 1, PathProbeHeaderSize - 1} {
		if _, _, ok := ParsePathProbe(make([]byte, n)); ok {
			t.Fatalf("ParsePathProbe(%d bytes) ok = true, want false", n)
		}
	}
}

func TestPathProbeAckRoundTrip(t *testing.T) {
	buf := EncodePathProbeAck(42, 1300)
	if len(buf) != PathProbeHeaderSize {
		t.Fatalf("ack len = %d, want %d", len(buf), PathProbeHeaderSize)
	}
	seq, cand, ok := ParsePathProbeAck(buf)
	if !ok || seq != 42 || cand != 1300 {
		t.Fatalf("ParsePathProbeAck = (%d,%d,%v), want (42,1300,true)", seq, cand, ok)
	}
	if bytes.Equal(buf, EncodePathProbeAck(43, 1300)) {
		t.Fatalf("ack for different seq must differ")
	}
}

// Frame type bytes are part of the wire contract; a collision here would
// silently corrupt multiplexing.
func TestPathProbeFrameTypeDistinct(t *testing.T) {
	types := map[byte]string{
		FrameGossip:       "gossip",
		FrameLinkPing:     "ping",
		FrameLinkPong:     "pong",
		FrameStripeAttach: "stripe-attach",
		FrameLaneAck:      "lane-ack",
		FrameLaneGauge:    "lane-gauge",
		FramePathProbe:    "path-probe",
		FramePathProbeAck: "path-probe-ack",
		FrameMeshPacket:   "mesh",
	}
	for ft, name := range types {
		if !IsControlFrame(ft) && ft != FrameMeshPacket {
			t.Fatalf("frame %s (0x%02x) not a control frame", name, ft)
		}
	}
	if FramePathProbe == FramePathProbeAck {
		t.Fatalf("probe and ack share frame type 0x%02x", FramePathProbe)
	}
}
