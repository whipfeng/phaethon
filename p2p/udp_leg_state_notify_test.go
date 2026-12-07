package p2p

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"phaethon/frame"
)

// stubLegTransport blocks forever in Recv and no-ops sends — enough to host a
// udpLegTransport for state-notify tests.
type stubLegTransport struct {
	closed atomic.Bool
}

func (s *stubLegTransport) Send(frameType byte, payload []byte, isControl bool) error { return nil }
func (s *stubLegTransport) SendBatch(frames []frame.Frame) error                      { return nil }
func (s *stubLegTransport) Recv() (byte, []byte, error) {
	<-time.After(time.Hour)
	return 0, nil, errors.New("closed")
}
func (s *stubLegTransport) Close() error { s.closed.Store(true); return nil }

// 宣告态变化必须立即触发 mesh 补发 gossip（设计 §3 R2）：进入宣告态发一次，
// 撤回再发一次；不再周期重发（旧 5s notify 机制已删除）。
func TestUDPLegStateNotifyOnAdvertiseTransitions(t *testing.T) {
	base := &stubLegTransport{}
	tr := newUDPLegTransport(base, false, "", nil, 0)
	defer tr.Close()

	var calls atomic.Int32
	tr.SetStateNotify(func() { calls.Add(1) })

	// 对端宣告 udp:true → 本端 FSM None→Advertising（同步路径，无需等待）
	tr.onPeerGossip(true, 0)
	if n := calls.Load(); n != 1 {
		t.Fatalf("state notify fired %d times entering advertising, want 1", n)
	}

	// 对端撤回 udp:false → 本端 withdraw 退出宣告态 → 再触发一次
	tr.onPeerGossip(false, 0)
	if n := calls.Load(); n != 2 {
		t.Fatalf("state notify fired %d times after withdraw, want 2", n)
	}
}

func TestUDPLegSilenceFallsBackToBaseTransport(t *testing.T) {
	base := newFakeFrameTransport()
	tr := newUDPLegTransport(base, true, "", nil, 0)
	defer tr.Close()

	tr.fsmMu.Lock()
	tr.fsm.phase = udpLegActive
	tr.fsm.channelReady = true
	tr.fsm.peerPort = 40000
	tr.fsmMu.Unlock()
	now := time.Now()
	atomic.StoreInt64(&tr.lastOutNano, now.Add(-time.Second).UnixNano())
	atomic.StoreInt64(&tr.lastInNano, now.Add(-6*time.Second).UnixNano())
	tr.checkLegSilence(now)

	tr.fsmMu.Lock()
	phase := tr.fsm.Phase()
	viaUDP := tr.fsm.RouteDataViaUDP()
	tr.fsmMu.Unlock()
	if phase != udpLegBackoff || viaUDP {
		t.Fatalf("after silence phase=%v viaUDP=%v, want backoff/false", phase, viaUDP)
	}

	if err := tr.Send(frame.FrameMeshPacket, []byte{1}, false); err != nil {
		t.Fatalf("send after fallback: %v", err)
	}
	if err := tr.SendBatch([]frame.Frame{
		{Type: frame.FrameMeshPacket, Payload: []byte{2}},
		{Type: frame.FrameMeshPacket, Payload: []byte{3}},
	}); err != nil {
		t.Fatalf("batch after fallback: %v", err)
	}
	for _, want := range [][]byte{{1}, {2}, {3}} {
		got := recvFakeFrame(t, base.sendCh)
		if got.Type != frame.FrameMeshPacket || string(got.Payload) != string(want) {
			t.Fatalf("base frame = type=%d payload=%v, want mesh/%v", got.Type, got.Payload, want)
		}
	}
	select {
	case <-base.closed:
		t.Fatal("UDP fallback closed the base transport")
	default:
	}
}
