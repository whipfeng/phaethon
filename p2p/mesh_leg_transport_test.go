package p2p

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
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

func meshPingPayload(seq uint32) []byte {
	b, _ := json.Marshal(PingInfo{Timestamp: time.Now().UnixNano(), Seq: seq})
	return b
}

// activateMesh drives one leg probe to completion: gossip opens probing, the
// ping leaves on the leg, and its pong returns over the BIND base, promoting
// the leg to active.
func activateMesh(t *testing.T, tr *meshLegTransport, base, carrier *fakeFrameTransport, seq uint32) {
	t.Helper()
	tr.OnPeerGossip(true, 7)
	waitMesh(t, "carrier attached (probing)", tr.routeProbeViaMesh)

	if err := tr.Send(frame.FrameLinkPing, meshPingPayload(seq), false); err != nil {
		t.Fatalf("send probe ping: %v", err)
	}
	if fr := recvFakeFrame(t, carrier.sendCh); fr.Type != frame.FrameLinkPing {
		t.Fatalf("carrier got %#x, want ping", fr.Type)
	}

	base.recvCh <- frame.Frame{Type: frame.FrameLinkPong, Payload: meshPingPayload(seq)}
	if ft, _, err := tr.Recv(); err != nil || ft != frame.FrameLinkPong {
		t.Fatalf("recv probe pong = %#x %v", ft, err)
	}
	waitMesh(t, "mesh active", func() bool { return tr.LegPhase() == "active" })
}

func TestMeshLegTransportProbationRoutesOnlyPings(t *testing.T) {
	base := newFakeFrameTransport()
	carrier := newFakeFrameTransport()
	tr := newMeshLegTransport(base, true, true)
	defer tr.Close()

	tr.SetDialer(func(seq uint16, gen uint64) (frame.FrameTransport, error) { return carrier, nil })
	tr.OnPeerGossip(true, 7)
	waitMesh(t, "probing carrier", tr.routeProbeViaMesh)

	// Gossip always stays on the BIND base.
	if err := tr.Send(frame.FrameGossip, []byte("g"), true); err != nil {
		t.Fatalf("send gossip: %v", err)
	}
	if fr := recvFakeFrame(t, base.sendCh); fr.Type != frame.FrameGossip {
		t.Fatalf("base got %#x, want gossip", fr.Type)
	}

	// Data is unproven: it must stay on BIND while probing.
	if err := tr.Send(frame.FrameMeshPacket, []byte("d"), false); err != nil {
		t.Fatalf("send mesh: %v", err)
	}
	if fr := recvFakeFrame(t, base.sendCh); fr.Type != frame.FrameMeshPacket || string(fr.Payload) != "d" {
		t.Fatalf("base got %#x %q, want mesh data", fr.Type, fr.Payload)
	}

	// The probe ping rides the leg.
	if err := tr.Send(frame.FrameLinkPing, meshPingPayload(1), false); err != nil {
		t.Fatalf("send ping: %v", err)
	}
	if fr := recvFakeFrame(t, carrier.sendCh); fr.Type != frame.FrameLinkPing {
		t.Fatalf("carrier got %#x, want ping", fr.Type)
	}

	// Pong is the out-of-band ack: always BIND, in every phase.
	if err := tr.Send(frame.FrameLinkPong, meshPingPayload(1), true); err != nil {
		t.Fatalf("send pong: %v", err)
	}
	if fr := recvFakeFrame(t, base.sendCh); fr.Type != frame.FrameLinkPong {
		t.Fatalf("base got %#x, want pong", fr.Type)
	}
}

func TestMeshLegTransportProbeAckActivates(t *testing.T) {
	base := newFakeFrameTransport()
	carrier := newFakeFrameTransport()
	tr := newMeshLegTransport(base, true, true)
	defer tr.Close()

	tr.SetDialer(func(seq uint16, gen uint64) (frame.FrameTransport, error) { return carrier, nil })
	activateMesh(t, tr, base, carrier, 2)

	// Confirmed leg now carries data; pong still rides BIND.
	if err := tr.Send(frame.FrameMeshPacket, []byte("d"), false); err != nil {
		t.Fatalf("send mesh: %v", err)
	}
	if fr := recvFakeFrame(t, carrier.sendCh); fr.Type != frame.FrameMeshPacket || string(fr.Payload) != "d" {
		t.Fatalf("carrier got %#x %q, want mesh data", fr.Type, fr.Payload)
	}
	if err := tr.Send(frame.FrameLinkPong, meshPingPayload(2), true); err != nil {
		t.Fatalf("send pong: %v", err)
	}
	if fr := recvFakeFrame(t, base.sendCh); fr.Type != frame.FrameLinkPong {
		t.Fatalf("base got %#x, want pong", fr.Type)
	}
}

// A pong for a ping that never left on the leg must not confirm it: otherwise
// an in-flight BIND pong could mask a black-holed leg.
func TestMeshLegTransportUnmatchedPongDoesNotActivate(t *testing.T) {
	base := newFakeFrameTransport()
	carrier := newFakeFrameTransport()
	tr := newMeshLegTransport(base, true, true)
	defer tr.Close()

	tr.SetDialer(func(seq uint16, gen uint64) (frame.FrameTransport, error) { return carrier, nil })
	tr.OnPeerGossip(true, 7)
	waitMesh(t, "probing carrier", tr.routeProbeViaMesh)

	base.recvCh <- frame.Frame{Type: frame.FrameLinkPong, Payload: meshPingPayload(99)}
	if ft, _, err := tr.Recv(); err != nil || ft != frame.FrameLinkPong {
		t.Fatalf("recv pong = %#x %v", ft, err)
	}
	time.Sleep(100 * time.Millisecond)
	if phase := tr.LegPhase(); phase != "probing" {
		t.Fatalf("phase = %q, want probing after unmatched pong", phase)
	}
}

// K without a matching pong retracts the whole leg to BIND; the session is not
// torn down (that is the original death loop this design fixes).
func TestMeshLegTransportProbeTimeoutRetracts(t *testing.T) {
	base := newFakeFrameTransport()
	carrier := newFakeFrameTransport()
	tr := newMeshLegTransport(base, true, true)
	defer tr.Close()

	tr.SetDialer(func(seq uint16, gen uint64) (frame.FrameTransport, error) { return carrier, nil })
	tr.OnPeerGossip(true, 7)
	waitMesh(t, "probing", func() bool { return tr.LegPhase() == "probing" })

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && tr.LegPhase() != "backoff" {
		time.Sleep(20 * time.Millisecond)
	}
	if phase := tr.LegPhase(); phase != "backoff" {
		t.Fatalf("phase = %q, want backoff after K", phase)
	}
	// Data and pings return to BIND.
	if err := tr.Send(frame.FrameMeshPacket, []byte("d"), false); err != nil {
		t.Fatalf("send: %v", err)
	}
	if fr := recvFakeFrame(t, base.sendCh); fr.Type != frame.FrameMeshPacket {
		t.Fatalf("base got %#x, want mesh data", fr.Type)
	}
	if err := tr.Send(frame.FrameLinkPing, meshPingPayload(3), false); err != nil {
		t.Fatalf("send ping: %v", err)
	}
	if fr := recvFakeFrame(t, base.sendCh); fr.Type != frame.FrameLinkPing {
		t.Fatalf("base got %#x, want ping", fr.Type)
	}
}

func TestMeshLegTransportSendBatchSplits(t *testing.T) {
	base := newFakeFrameTransport()
	carrier := newFakeFrameTransport()
	tr := newMeshLegTransport(base, true, true)
	defer tr.Close()

	tr.SetDialer(func(seq uint16, gen uint64) (frame.FrameTransport, error) { return carrier, nil })
	activateMesh(t, tr, base, carrier, 4)

	batch := []frame.Frame{
		{Type: frame.FrameMeshPacket, Payload: []byte("m1")},
		{Type: frame.FrameGossip, Payload: []byte("g"), Control: true},
		{Type: frame.FrameMeshPacket, Payload: []byte("m2")},
		{Type: frame.FrameLinkPong, Payload: meshPingPayload(4), Control: true},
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
	if fr := recvFakeFrame(t, base.sendCh); fr.Type != frame.FrameLinkPong {
		t.Fatalf("base got %#x, want pong", fr.Type)
	}
}

func TestMeshLegTransportRecvMerges(t *testing.T) {
	base := newFakeFrameTransport()
	carrier := newFakeFrameTransport()
	tr := newMeshLegTransport(base, true, true)
	defer tr.Close()

	tr.SetDialer(func(seq uint16, gen uint64) (frame.FrameTransport, error) { return carrier, nil })
	activateMesh(t, tr, base, carrier, 5)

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
	tr := newMeshLegTransport(base, true, true)
	defer tr.Close()

	tr.SetDialer(func(seq uint16, gen uint64) (frame.FrameTransport, error) { return carrier, nil })
	activateMesh(t, tr, base, carrier, 6)

	carrier.sendErr = errors.New("boom")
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

	// The passive side has no FSM and no leg-inbound evidence yet: data and
	// probes all stay on BIND, pong included.
	for _, ft := range []byte{frame.FrameMeshPacket, frame.FrameLinkPing, frame.FrameLinkPong} {
		if err := tr.Send(ft, []byte("x"), false); err != nil {
			t.Fatalf("send %#x: %v", ft, err)
		}
		if fr := recvFakeFrame(t, base.sendCh); fr.Type != ft {
			t.Fatalf("base got %#x, want %#x", fr.Type, ft)
		}
	}

	// Inbound leg traffic proves the leg delivered; data then rides the GET
	// drain.
	if err := c.PushInbound(frame.FrameMeshPacket, []byte("in")); err != nil {
		t.Fatalf("push inbound: %v", err)
	}
	ft, payload, err := tr.Recv()
	if err != nil || ft != frame.FrameMeshPacket || string(payload) != "in" {
		t.Fatalf("recv = %#x %q %v, want mesh/in", ft, payload, err)
	}
	waitMesh(t, "passive leg healthy", tr.routeDataViaMesh)

	if err := tr.Send(frame.FrameMeshPacket, []byte("out"), false); err != nil {
		t.Fatalf("send: %v", err)
	}
	batch, ok, retired := c.nextBatch(context.Background(), 1, 2*time.Second)
	if !ok || retired || len(batch.Frames) != 1 {
		t.Fatalf("nextBatch ok=%v retired=%v frames=%d", ok, retired, len(batch.Frames))
	}
	if fr := batch.Frames[0]; fr.Type != frame.FrameMeshPacket || string(fr.Payload) != "out" {
		t.Fatalf("outbound = %#x %q", fr.Type, fr.Payload)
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
	tr.SetDialer(func(seq uint16, gen uint64) (frame.FrameTransport, error) { return newFakeFrameTransport(), nil })
	tr.OnPeerGossip(true, 7)
	waitMesh(t, "probing", func() bool { return tr.LegPhase() == "probing" })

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
	waitMesh(t, "probing restored", func() bool { return tr.LegPhase() == "probing" })
	waitMesh(t, "carrier restored", tr.routeProbeViaMesh)
}

func recvPassiveFrame(t *testing.T, c *passiveMeshLegCarrier) frame.Frame {
	t.Helper()
	select {
	case r := <-c.in:
		if r.err != nil {
			t.Fatalf("recv: %v", r.err)
		}
		return frame.Frame{Type: r.frameType, Payload: r.payload}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for passive frame")
		return frame.Frame{}
	}
}

func expectNoPassiveFrame(t *testing.T, c *passiveMeshLegCarrier) {
	t.Helper()
	time.Sleep(100 * time.Millisecond)
	select {
	case r := <-c.in:
		t.Fatalf("unexpected passive frame: %q", r.payload)
	default:
	}
}

// A new X-G generation must drop the stale gap wait: the reorder base snaps to
// the first batch of the new request set and it is delivered at once.
func TestPassiveMeshLegGenerationResetsBase(t *testing.T) {
	c := newPassiveMeshLegCarrier()
	defer c.Close()

	mk := func(payload string) []frame.Frame {
		return []frame.Frame{{Type: frame.FrameMeshPacket, Payload: []byte(payload)}}
	}

	// Request set 1: batch 1 arrives, batch 2 is lost.
	if err := c.PushBatch(1, 1, 1, mk("g1-s1")); err != nil {
		t.Fatal(err)
	}
	if fr := recvPassiveFrame(t, c); string(fr.Payload) != "g1-s1" {
		t.Fatalf("got %q, want g1-s1", fr.Payload)
	}
	// Batch 3 of set 1 is buffered behind the missing batch 2.
	if err := c.PushBatch(3, 1, 1, mk("g1-s3")); err != nil {
		t.Fatal(err)
	}
	expectNoPassiveFrame(t, c)

	// Request set 2 starts at write seq 10 (link-scoped counter); the old gap
	// must not delay it.
	if err := c.PushBatch(10, 2, 10, mk("g2-s10")); err != nil {
		t.Fatal(err)
	}
	if fr := recvPassiveFrame(t, c); string(fr.Payload) != "g2-s10" {
		t.Fatalf("got %q, want g2-s10 (stale generation skipped)", fr.Payload)
	}
	c.postMu.Lock()
	pending := len(c.postPending)
	next := c.postNext
	c.postMu.Unlock()
	if pending != 0 || next != 11 {
		t.Fatalf("pending=%d next=%d, want 0/11", pending, next)
	}
}

// A concurrent POST landing first must not shift the base: the set's own first
// X-S (X-G0) is the anchor, so earlier batches still deliver in order.
func TestPassiveMeshLegGenerationKeepsSetOrder(t *testing.T) {
	c := newPassiveMeshLegCarrier()
	defer c.Close()

	mk := func(payload string) []frame.Frame {
		return []frame.Frame{{Type: frame.FrameMeshPacket, Payload: []byte(payload)}}
	}

	// Set 2's batch 12 overtakes batches 10 and 11 on the wire.
	if err := c.PushBatch(12, 2, 10, mk("s12")); err != nil {
		t.Fatal(err)
	}
	expectNoPassiveFrame(t, c)
	if err := c.PushBatch(10, 2, 10, mk("s10")); err != nil {
		t.Fatal(err)
	}
	if err := c.PushBatch(11, 2, 10, mk("s11")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"s10", "s11", "s12"} {
		if fr := recvPassiveFrame(t, c); string(fr.Payload) != want {
			t.Fatalf("got %q, want %q", fr.Payload, want)
		}
	}
}

// A GET of the previous request set must be retired the moment a newer set
// starts, so its abandoned response can never consume a batch.
func TestPassiveMeshLegGetRetiresPreviousSet(t *testing.T) {
	c := newPassiveMeshLegCarrier()
	defer c.Close()

	retiredCh := make(chan bool, 1)
	go func() {
		_, _, retired := c.nextBatch(context.Background(), 1, 10*time.Second)
		retiredCh <- retired
	}()
	time.Sleep(30 * time.Millisecond)

	if _, _, retired := c.nextBatch(context.Background(), 2, 50*time.Millisecond); retired {
		t.Fatal("set-2 GET unexpectedly retired")
	}
	select {
	case retired := <-retiredCh:
		if !retired {
			t.Fatal("set-1 GET was not retired by the new generation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("set-1 GET did not return after retire")
	}
}

// Batches queued before the first GET belong to the new request set: the base
// anchors at the oldest one so nothing is dropped as stale.
func TestPassiveMeshLegGetCarriesQueuedBatches(t *testing.T) {
	c := newPassiveMeshLegCarrier()
	defer c.Close()

	for _, p := range []string{"a", "b"} {
		if err := c.Send(frame.FrameMeshPacket, []byte(p), false); err != nil {
			t.Fatalf("send %q: %v", p, err)
		}
	}
	time.Sleep(50 * time.Millisecond)

	var got []string
	var base, lastSeq uint64
	for len(got) < 2 {
		batch, ok, retired := c.nextBatch(context.Background(), 7, time.Second)
		if !ok || retired {
			t.Fatalf("nextBatch ok=%v retired=%v", ok, retired)
		}
		if base == 0 {
			base = batch.Base
		}
		if batch.Seq != 0 {
			if batch.Seq <= lastSeq {
				t.Fatalf("X-B went backwards: %d after %d", batch.Seq, lastSeq)
			}
			lastSeq = batch.Seq
		}
		for _, f := range batch.Frames {
			got = append(got, string(f.Payload))
		}
	}
	if base != 1 {
		t.Fatalf("base = %d, want 1 (oldest queued batch)", base)
	}
	if got[0] != "a" || got[1] != "b" {
		t.Fatalf("order = %v, want [a b]", got)
	}
}

// A batch still in deliver's hand-off when the set switches is not visible in
// the retired channel, yet the new base must include it: otherwise the client
// anchors past it and drops the first post-reconnect batch.
func TestPassiveMeshLegGetBaseIncludesInFlightBatch(t *testing.T) {
	c := newPassiveMeshLegCarrier()
	defer c.Close()

	c.beginGetGen(1)
	c.getMu.Lock()
	c.pendingSeq = 5
	c.getMu.Unlock()

	base, _, _ := c.beginGetGen(2)
	if base != 5 {
		t.Fatalf("base = %d, want 5 (in-flight batch)", base)
	}
}

// If the switch drains the batch mid-hand-off it must be carried exactly once;
// if the drain missed it, deliver re-hands it. Either way the new set sees one
// copy, never zero and never two.
func TestPassiveMeshLegDeliverHandsOffOnce(t *testing.T) {
	c := newPassiveMeshLegCarrier()
	defer c.Close()

	c.beginGetGen(1)
	c.getMu.Lock()
	ch := c.getCh
	c.getMu.Unlock()
	for i := 1; i <= cap(ch); i++ {
		ch <- meshLegDispatch{seq: uint64(i)}
	}

	done := make(chan struct{})
	go func() {
		c.deliver(meshLegDispatch{seq: 100})
		close(done)
	}()
	time.Sleep(20 * time.Millisecond) // deliver is blocked on the full channel
	c.beginGetGen(2)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("deliver did not finish after the generation switch")
	}

	c.getMu.Lock()
	cur := c.getCh
	c.getMu.Unlock()
	count := 0
	for {
		select {
		case d := <-cur:
			if d.seq == 100 {
				count++
			}
			continue
		default:
		}
		break
	}
	if count != 1 {
		t.Fatalf("batch 100 handed off %d times, want 1", count)
	}
}

// A gap in X-S only skips sequences that never arrived; batches already
// received stay buffered and are delivered in order once the gap times out.
func TestPassiveMeshLegPostGapDeliversReceivedBatches(t *testing.T) {
	c := newPassiveMeshLegCarrier()
	defer c.Close()

	mk := func(payload string) []frame.Frame {
		return []frame.Frame{{Type: frame.FrameMeshPacket, Payload: []byte(payload)}}
	}

	if err := c.PushBatch(1, 1, 1, mk("s1")); err != nil {
		t.Fatal(err)
	}
	if fr := recvPassiveFrame(t, c); string(fr.Payload) != "s1" {
		t.Fatalf("got %q, want s1", fr.Payload)
	}
	if err := c.PushBatch(3, 1, 1, mk("s3")); err != nil {
		t.Fatal(err)
	}
	if err := c.PushBatch(4, 1, 1, mk("s4")); err != nil {
		t.Fatal(err)
	}
	expectNoPassiveFrame(t, c)

	// Force the gap timeout instead of waiting out meshLegPostGap.
	c.postMu.Lock()
	c.postGapAt = time.Now().Add(-2 * meshLegPostGap)
	c.postMu.Unlock()
	select {
	case c.postWake <- struct{}{}:
	default:
	}

	for _, want := range []string{"s3", "s4"} {
		if fr := recvPassiveFrame(t, c); string(fr.Payload) != want {
			t.Fatalf("got %q, want %q", fr.Payload, want)
		}
	}
}

// A POST from a retired request set that arrives late must not flip the carrier
// back: doing so would discard the live set's buffered batches.
func TestPassiveMeshLegPushIgnoresStaleGeneration(t *testing.T) {
	c := newPassiveMeshLegCarrier()
	defer c.Close()

	mk := func(payload string) []frame.Frame {
		return []frame.Frame{{Type: frame.FrameMeshPacket, Payload: []byte(payload)}}
	}

	if err := c.PushBatch(10, 2, 10, mk("g2-s10")); err != nil {
		t.Fatal(err)
	}
	if fr := recvPassiveFrame(t, c); string(fr.Payload) != "g2-s10" {
		t.Fatalf("got %q, want g2-s10", fr.Payload)
	}
	// s12 waits behind the missing s11.
	if err := c.PushBatch(12, 2, 10, mk("g2-s12")); err != nil {
		t.Fatal(err)
	}
	// A stale generation-1 POST must be ignored, not reset the reorder state.
	if err := c.PushBatch(11, 1, 1, mk("g1-s11")); err != nil {
		t.Fatal(err)
	}
	c.postMu.Lock()
	gen, next, pending := c.postGen, c.postNext, len(c.postPending)
	c.postMu.Unlock()
	if gen != 2 || next != 11 || pending != 1 {
		t.Fatalf("gen=%d next=%d pending=%d, want 2/11/1 (stale POST must not reset)", gen, next, pending)
	}
	expectNoPassiveFrame(t, c)

	if err := c.PushBatch(11, 2, 10, mk("g2-s11")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"g2-s11", "g2-s12"} {
		if fr := recvPassiveFrame(t, c); string(fr.Payload) != want {
			t.Fatalf("got %q, want %q", fr.Payload, want)
		}
	}
}

// A GET from a retired request set that arrives late is answered "retired"
// instead of switching the carrier back and stealing a live batch.
func TestPassiveMeshLegGetIgnoresStaleGeneration(t *testing.T) {
	c := newPassiveMeshLegCarrier()
	defer c.Close()

	c.beginGetGen(2)
	if _, _, retired := c.nextBatch(context.Background(), 1, time.Second); !retired {
		t.Fatal("stale generation GET was not retired")
	}
	c.getMu.Lock()
	gen := c.getGen
	c.getMu.Unlock()
	if gen != 2 {
		t.Fatalf("getGen = %d, want 2 (stale GET must not switch back)", gen)
	}
}

func TestMeshLegWantInflight(t *testing.T) {
	c := newPassiveMeshLegCarrier()
	defer c.Close()

	if got := c.wantInflight(); got != 1 {
		t.Fatalf("empty want = %d, want 1", got)
	}

	// produced - dequeued is the queued work; X-N is that plus one waiter.
	atomic.StoreUint64(&c.dispatchSeq, 5)
	atomic.StoreUint64(&c.dequeuedSeq, 2)
	if got := c.wantInflight(); got != 4 {
		t.Fatalf("backlog want = %d, want 4", got)
	}

	// A poll timeout still reports the suggestion so the client can grow.
	b, ok, retired := c.nextBatch(context.Background(), 1, 20*time.Millisecond)
	if !ok || retired || b.Want != 4 {
		t.Fatalf("timeout batch ok=%v retired=%v want=%d", ok, retired, b.Want)
	}

	// A pathological backlog must not produce an absurd header value.
	atomic.StoreUint64(&c.dispatchSeq, 10000)
	atomic.StoreUint64(&c.dequeuedSeq, 0)
	if got := c.wantInflight(); got != meshLegWantMax {
		t.Fatalf("clamped want = %d, want %d", got, meshLegWantMax)
	}
}

func TestMeshLegNextBatchCountsDequeue(t *testing.T) {
	c := newPassiveMeshLegCarrier()
	defer c.Close()

	if err := c.Send(frame.FrameMeshPacket, []byte("x"), false); err != nil {
		t.Fatalf("send: %v", err)
	}
	b, ok, retired := c.nextBatch(context.Background(), 1, 2*time.Second)
	if !ok || retired || len(b.Frames) != 1 {
		t.Fatalf("nextBatch ok=%v retired=%v frames=%d", ok, retired, len(b.Frames))
	}
	if got := atomic.LoadUint64(&c.dequeuedSeq); got != 1 {
		t.Fatalf("dequeuedSeq = %d, want 1", got)
	}
	if b.Want != 1 {
		t.Fatalf("want after draining = %d, want 1", b.Want)
	}
}

// TestMeshLegWantDrainsBacklogWithConcurrentGets proves the X-N contract end
// to end on the passive side: with K batches queued the hint is K+1, and a
// client that opens that many GETs drains every batch with exactly one waiter
// left over. This is the behavior the dialer's loop controller consumes.
func TestMeshLegWantDrainsBacklogWithConcurrentGets(t *testing.T) {
	c := newPassiveMeshLegCarrier()
	defer c.Close()

	const batches = 12
	for i := 0; i < batches; i++ {
		if err := c.Send(frame.FrameMeshPacket, []byte{byte(i)}, false); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		// Wait for this frame to become its own dispatch batch so the queued
		// work is exactly `batches`, not one coalesced super-batch.
		waitMesh(t, "dispatch increment", func() bool {
			return atomic.LoadUint64(&c.dispatchSeq) == uint64(i+1)
		})
	}

	first, ok, retired := c.nextBatch(context.Background(), 1, time.Second)
	if !ok || retired || len(first.Frames) != 1 {
		t.Fatalf("first batch ok=%v retired=%v frames=%d", ok, retired, len(first.Frames))
	}
	if first.Want != batches {
		t.Fatalf("first X-N = %d, want %d (K batches queued, one just taken)", first.Want, batches)
	}

	// Open exactly the hinted number of GETs; the backlog must all arrive and
	// the surplus waiters must return empty polls (X-N=1).
	type result struct {
		frames int
		want   int
	}
	results := make(chan result, first.Want)
	for i := 0; i < first.Want; i++ {
		go func() {
			b, ok, retired := c.nextBatch(context.Background(), 1, 100*time.Millisecond)
			if !ok || retired {
				results <- result{want: -1}
				return
			}
			results <- result{frames: len(b.Frames), want: b.Want}
		}()
	}

	gotFrames := len(first.Frames)
	empties := 0
	for i := 0; i < first.Want; i++ {
		r := <-results
		if r.want == -1 {
			t.Fatalf("concurrent GET got ok=false/retired")
		}
		gotFrames += r.frames
		if r.frames == 0 {
			empties++
		}
	}
	if gotFrames != batches {
		t.Fatalf("drained frames = %d, want %d", gotFrames, batches)
	}
	if empties != 1 {
		t.Fatalf("empty waiters = %d, want exactly 1", empties)
	}
}
