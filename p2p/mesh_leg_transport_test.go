package p2p

import (
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"phaethon/frame"
)

type fakeFrameTransport struct {
	sendCh  chan frame.Frame
	recvCh  chan frame.Frame
	closed  chan struct{}
	once    sync.Once
	sendErr error
}

func newFakeFrameTransport() *fakeFrameTransport {
	return &fakeFrameTransport{
		sendCh: make(chan frame.Frame, 32),
		recvCh: make(chan frame.Frame, 32),
		closed: make(chan struct{}),
	}
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	c := make([]byte, len(b))
	copy(c, b)
	return c
}

func (f *fakeFrameTransport) Send(frameType byte, payload []byte, isControl bool) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sendCh <- frame.Frame{Type: frameType, Payload: cloneBytes(payload), Control: isControl}
	return nil
}

func (f *fakeFrameTransport) SendBatch(frames []frame.Frame) error {
	for _, fr := range frames {
		if err := f.Send(fr.Type, fr.Payload, fr.Control); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeFrameTransport) Recv() (byte, []byte, error) {
	select {
	case fr := <-f.recvCh:
		return fr.Type, fr.Payload, nil
	case <-f.closed:
		return 0, nil, io.ErrClosedPipe
	}
}

func (f *fakeFrameTransport) Close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

func recvFakeFrame(t *testing.T, ch <-chan frame.Frame) frame.Frame {
	t.Helper()
	select {
	case fr := <-ch:
		return fr
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for frame")
		return frame.Frame{}
	}
}

func waitMesh(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestMeshLegTransportRoutesByType(t *testing.T) {
	base := newFakeFrameTransport()
	carrier := newFakeFrameTransport()
	tr := newMeshLegTransport(base, true, true)
	defer tr.Close()

	tr.SetDialer(func(seq uint16) (frame.FrameTransport, error) {
		if seq != 7 {
			t.Errorf("dial seq = %d, want 7", seq)
		}
		return carrier, nil
	})
	tr.OnPeerGossip(true, 7)
	waitMesh(t, "mesh active", tr.routeDataViaMesh)

	// Gossip always stays on the BIND base.
	if err := tr.Send(frame.FrameGossip, []byte("g"), true); err != nil {
		t.Fatalf("send gossip: %v", err)
	}
	if fr := recvFakeFrame(t, base.sendCh); fr.Type != frame.FrameGossip {
		t.Fatalf("base got type %#x, want gossip", fr.Type)
	}

	// Mesh data and link probes ride the leg.
	if err := tr.Send(frame.FrameMeshPacket, []byte("d"), false); err != nil {
		t.Fatalf("send mesh: %v", err)
	}
	if fr := recvFakeFrame(t, carrier.sendCh); fr.Type != frame.FrameMeshPacket || string(fr.Payload) != "d" {
		t.Fatalf("carrier got %#x %q, want mesh data", fr.Type, fr.Payload)
	}
	if err := tr.Send(frame.FrameLinkPing, []byte("p"), false); err != nil {
		t.Fatalf("send ping: %v", err)
	}
	if fr := recvFakeFrame(t, carrier.sendCh); fr.Type != frame.FrameLinkPing {
		t.Fatalf("carrier got %#x, want ping", fr.Type)
	}
}

func TestMeshLegTransportSendBatchSplits(t *testing.T) {
	base := newFakeFrameTransport()
	carrier := newFakeFrameTransport()
	tr := newMeshLegTransport(base, true, true)
	defer tr.Close()

	tr.SetDialer(func(seq uint16) (frame.FrameTransport, error) { return carrier, nil })
	tr.OnPeerGossip(true, 7)
	waitMesh(t, "mesh active", tr.routeDataViaMesh)

	batch := []frame.Frame{
		{Type: frame.FrameMeshPacket, Payload: []byte("m1")},
		{Type: frame.FrameGossip, Payload: []byte("g"), Control: true},
		{Type: frame.FrameMeshPacket, Payload: []byte("m2")},
	}
	if err := tr.SendBatch(batch); err != nil {
		t.Fatalf("send batch: %v", err)
	}
	if fr := recvFakeFrame(t, carrier.sendCh); string(fr.Payload) != "m1" {
		t.Fatalf("carrier first = %q, want m1", fr.Payload)
	}
	if fr := recvFakeFrame(t, carrier.sendCh); string(fr.Payload) != "m2" {
		t.Fatalf("carrier second = %q, want m2", fr.Payload)
	}
	if fr := recvFakeFrame(t, base.sendCh); fr.Type != frame.FrameGossip {
		t.Fatalf("base got %#x, want gossip", fr.Type)
	}
}

func TestMeshLegTransportRecvMerges(t *testing.T) {
	base := newFakeFrameTransport()
	carrier := newFakeFrameTransport()
	tr := newMeshLegTransport(base, true, true)
	defer tr.Close()

	tr.SetDialer(func(seq uint16) (frame.FrameTransport, error) { return carrier, nil })
	tr.OnPeerGossip(true, 7)
	waitMesh(t, "mesh active", tr.routeDataViaMesh)

	carrier.recvCh <- frame.Frame{Type: frame.FrameMeshPacket, Payload: []byte("leg")}
	ft, payload, err := tr.Recv()
	if err != nil || ft != frame.FrameMeshPacket || string(payload) != "leg" {
		t.Fatalf("recv = %#x %q %v, want mesh/leg", ft, payload, err)
	}

	// Control frames from the base keep priority.
	base.recvCh <- frame.Frame{Type: frame.FrameGossip, Payload: []byte("g")}
	ft, payload, err = tr.Recv()
	if err != nil || ft != frame.FrameGossip || string(payload) != "g" {
		t.Fatalf("recv = %#x %q %v, want gossip/g", ft, payload, err)
	}
}

func TestMeshLegTransportFallsBackOnWriteError(t *testing.T) {
	base := newFakeFrameTransport()
	carrier := newFakeFrameTransport()
	carrier.sendErr = errors.New("boom")
	tr := newMeshLegTransport(base, true, true)
	defer tr.Close()

	tr.SetDialer(func(seq uint16) (frame.FrameTransport, error) { return carrier, nil })
	tr.OnPeerGossip(true, 7)
	waitMesh(t, "mesh active", tr.routeDataViaMesh)

	if err := tr.Send(frame.FrameMeshPacket, []byte("d"), false); err != nil {
		t.Fatalf("leg write error must not surface: %v", err)
	}
	waitMesh(t, "backoff after write error", func() bool { return tr.LegPhase() == "backoff" })

	// After fallback, data returns to the BIND base.
	if err := tr.Send(frame.FrameMeshPacket, []byte("d2"), false); err != nil {
		t.Fatalf("send after fallback: %v", err)
	}
	if fr := recvFakeFrame(t, base.sendCh); fr.Type != frame.FrameMeshPacket || string(fr.Payload) != "d2" {
		t.Fatalf("base got %#x %q, want mesh data", fr.Type, fr.Payload)
	}
}

func TestMeshLegTransportPassive(t *testing.T) {
	base := newFakeFrameTransport()
	tr := newMeshLegTransport(base, false, false)
	defer tr.Close()

	c := tr.EnsurePassiveCarrier()
	if tr.LegPhase() != "passive" {
		t.Fatalf("phase = %q, want passive", tr.LegPhase())
	}

	// Outbound data rides the GET drain.
	if err := tr.Send(frame.FrameMeshPacket, []byte("out"), false); err != nil {
		t.Fatalf("send: %v", err)
	}
	select {
	case fr := <-c.Outbound():
		if fr.Type != frame.FrameMeshPacket || string(fr.Payload) != "out" {
			t.Fatalf("outbound = %#x %q", fr.Type, fr.Payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for outbound frame")
	}

	// POSTed frames surface through Recv.
	if err := c.PushInbound(frame.FrameMeshPacket, []byte("in")); err != nil {
		t.Fatalf("push inbound: %v", err)
	}
	ft, payload, err := tr.Recv()
	if err != nil || ft != frame.FrameMeshPacket || string(payload) != "in" {
		t.Fatalf("recv = %#x %q %v, want mesh/in", ft, payload, err)
	}

	// Gossip still stays on the base.
	if err := tr.Send(frame.FrameGossip, []byte("g"), true); err != nil {
		t.Fatalf("send gossip: %v", err)
	}
	if fr := recvFakeFrame(t, base.sendCh); fr.Type != frame.FrameGossip {
		t.Fatalf("base got %#x, want gossip", fr.Type)
	}
}

func TestMeshLegTransportUDPActiveSuppresses(t *testing.T) {
	base := newFakeFrameTransport()
	tr := newMeshLegTransport(base, true, true)
	defer tr.Close()

	// A fresh carrier per dial: the first one is closed when UDP suppresses it.
	tr.SetDialer(func(seq uint16) (frame.FrameTransport, error) { return newFakeFrameTransport(), nil })
	tr.OnPeerGossip(true, 7)
	waitMesh(t, "mesh active", tr.routeDataViaMesh)

	tr.SetUDPActive(true)
	if tr.LegPhase() != "none" {
		t.Fatalf("phase = %q, want none while UDP active", tr.LegPhase())
	}
	if err := tr.Send(frame.FrameMeshPacket, []byte("d"), false); err != nil {
		t.Fatalf("send: %v", err)
	}
	if fr := recvFakeFrame(t, base.sendCh); fr.Type != frame.FrameMeshPacket {
		t.Fatalf("base got %#x, want mesh data", fr.Type)
	}

	tr.SetUDPActive(false)
	waitMesh(t, "mesh restored", tr.routeDataViaMesh)
}
