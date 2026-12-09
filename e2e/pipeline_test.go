package e2e

import (
	"bytes"
	"net"
	"testing"
	"time"
)

// TestEndToEndPipeline exercises the complete data-plane chain:
// fragment -> seal -> delivery header -> parse -> open -> reassemble.
func TestEndToEndPipeline(t *testing.T) {
	caKey, ca := newCA(t)
	certA := issueCert(t, caKey, ca, "nodeA")
	certB := issueCert(t, caKey, ca, "nodeB")
	pool := x509Pool(ca)

	p := runPair(t,
		HandshakeConfig{Certificate: certA, RootCAs: pool, ExpectedPeer: "nodeB"},
		HandshakeConfig{Certificate: certB, RootCAs: pool, ExpectedPeer: "nodeA"},
	)
	if p.cerr != nil || p.serr != nil {
		t.Fatalf("handshake: %v %v", p.cerr, p.serr)
	}

	data := bytes.Repeat([]byte("PHAETHON-E2E-AEAD-"), 300) // 5400 bytes
	pieces, err := SplitPayload(0x01020304, data, 1200)
	if err != nil {
		t.Fatalf("split: %v", err)
	}

	src := net.IPv4(100, 3, 0, 2).To4()
	dst := net.IPv4(100, 2, 0, 4).To4()
	r := NewReassembler(8, 1<<20, time.Minute)

	var got []byte
	for _, piece := range pieces {
		sealed, err := p.client.SealFragment(42, &piece.Frag, piece.Payload)
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		wire, err := BuildDelivery(src, dst, sealed)
		if err != nil {
			t.Fatalf("delivery: %v", err)
		}
		gs, gd, payload, err := ParseDelivery(wire)
		if err != nil || !gs.Equal(src) || !gd.Equal(dst) {
			t.Fatalf("parse delivery: %v %s %s", err, gs, gd)
		}
		h, pt, err := p.server.Open(payload)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if h.FlowID != 42 || h.Frag == nil {
			t.Fatalf("header lost metadata: %+v", h)
		}
		buf, done, err := r.Add(h, pt)
		if err != nil {
			t.Fatalf("reassemble: %v", err)
		}
		if done {
			got = buf
		}
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("pipeline mismatch: got %d bytes want %d", len(got), len(data))
	}
}
