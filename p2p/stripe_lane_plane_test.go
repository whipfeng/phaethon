package p2p

import (
	"io"
	"sync"
	"testing"

	"phaethon/dialer"
	"phaethon/frame"
)

// frameRecorder is a FrameTransport that only records what was sent.
type frameRecorder struct {
	mu   sync.Mutex
	sent []byte
}

func (t *frameRecorder) Send(ft byte, payload []byte, isControl bool) error {
	t.mu.Lock()
	t.sent = append(t.sent, ft)
	t.mu.Unlock()
	return nil
}

func (t *frameRecorder) SendBatch(frames []frame.Frame) error {
	for _, f := range frames {
		if err := t.Send(f.Type, f.Payload, f.Control); err != nil {
			return err
		}
	}
	return nil
}

func (t *frameRecorder) Recv() (byte, []byte, error) { return 0, nil, io.EOF }
func (t *frameRecorder) Close() error               { return nil }

func (t *frameRecorder) sentTypes() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]byte(nil), t.sent...)
}

// planeDialer implements both P2PDialer and P2PDataLaneDialer.
type planeDialer struct {
	mu        sync.Mutex
	baseCalls int
	laneCalls int
	baseErr   error
	laneErr   error
	baseTr    frame.FrameTransport
	laneTr    frame.FrameTransport
}

func (d *planeDialer) DialP2P() (frame.FrameTransport, error) {
	d.mu.Lock()
	d.baseCalls++
	d.mu.Unlock()
	return d.baseTr, d.baseErr
}

func (d *planeDialer) DialP2PDataLane() (frame.FrameTransport, error) {
	d.mu.Lock()
	d.laneCalls++
	d.mu.Unlock()
	return d.laneTr, d.laneErr
}

func (d *planeDialer) calls() (int, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.baseCalls, d.laneCalls
}

// baseOnlyDialer implements only P2PDialer.
type baseOnlyDialer struct{ tr frame.FrameTransport }

func (d *baseOnlyDialer) DialP2P() (frame.FrameTransport, error) { return d.tr, nil }

func testLanePeer() *Peer {
	peer := &Peer{ID: "1", Seq: 7}
	peer.negotiatedVersion.Store(int32(P2PProtocolVersion))
	return peer
}

func TestDialStripeLanePrefersDataLaneDialer(t *testing.T) {
	laneTr := &frameRecorder{}
	baseTr := &frameRecorder{}
	d := &planeDialer{laneTr: laneTr, baseTr: baseTr}
	m := &P2PManager{meshNodeID: "test-node"}

	id, tr, err := m.dialStripeLane(testLanePeer(), d)
	if err != nil {
		t.Fatalf("dialStripeLane: %v", err)
	}
	if baseCalls, laneCalls := d.calls(); baseCalls != 0 || laneCalls != 1 {
		t.Fatalf("calls base=%d lane=%d, want base=0 lane=1", baseCalls, laneCalls)
	}
	if tr != laneTr || id == 0 {
		t.Fatalf("lane transport/id mismatch: tr=%p id=%d", tr, id)
	}
	if got := laneTr.sentTypes(); len(got) != 1 || got[0] != frame.FrameStripeAttach {
		t.Fatalf("lane attach frames = %v, want [FrameStripeAttach]", got)
	}
}

func TestDialStripeLaneFallsBackToBase(t *testing.T) {
	baseTr := &frameRecorder{}
	d := &planeDialer{baseTr: baseTr, laneErr: io.ErrClosedPipe}
	m := &P2PManager{meshNodeID: "test-node"}

	id, tr, err := m.dialStripeLane(testLanePeer(), d)
	if err != nil {
		t.Fatalf("dialStripeLane: %v", err)
	}
	if baseCalls, laneCalls := d.calls(); baseCalls != 1 || laneCalls != 1 {
		t.Fatalf("calls base=%d lane=%d, want base=1 lane=1", baseCalls, laneCalls)
	}
	if tr != baseTr || id == 0 {
		t.Fatalf("base transport/id mismatch: tr=%p id=%d", tr, id)
	}
	if got := baseTr.sentTypes(); len(got) != 1 || got[0] != frame.FrameStripeAttach {
		t.Fatalf("base attach frames = %v, want [FrameStripeAttach]", got)
	}
}

func TestDialStripeLaneWithoutDataLaneDialerUsesBase(t *testing.T) {
	baseTr := &frameRecorder{}
	m := &P2PManager{meshNodeID: "test-node"}

	if _, tr, err := m.dialStripeLane(testLanePeer(), &baseOnlyDialer{tr: baseTr}); err != nil {
		t.Fatalf("dialStripeLane: %v", err)
	} else if tr != baseTr {
		t.Fatalf("transport = %p, want base %p", tr, baseTr)
	}
}

var _ dialer.P2PDialer = (*planeDialer)(nil)
var _ dialer.P2PDataLaneDialer = (*planeDialer)(nil)
