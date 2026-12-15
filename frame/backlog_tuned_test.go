package frame

import "testing"

type backlogStubTransport struct {
	sent   int
	closed bool
}

func (s *backlogStubTransport) Send(byte, []byte, bool) error { s.sent++; return nil }
func (s *backlogStubTransport) SendBatch(frames []Frame) error {
	s.sent += len(frames)
	return nil
}
func (s *backlogStubTransport) Recv() (byte, []byte, error) { return 0, nil, nil }
func (s *backlogStubTransport) Close() error                { s.closed = true; return nil }

// TestBacklogTunedTransportDelegates pins the decorator contract: it must pass
// every FrameTransport call through unchanged and stay inert when there is no
// raw socket to tune (the TLS-inside-WS branch only gets the lowat controls).
func TestBacklogTunedTransportDelegates(t *testing.T) {
	base := &backlogStubTransport{}
	tr := NewBacklogTunedTransport(base, nil)

	if tr.KernelBacklogLimited() {
		t.Fatal("nil raw must not report a bounded kernel backlog")
	}
	if tr.SetKernelBacklogLimit(64 << 10) {
		t.Fatal("nil raw must reject a runtime limit")
	}
	if err := tr.Send(FrameMeshPacket, []byte("x"), false); err != nil || base.sent != 1 {
		t.Fatalf("Send not delegated: err=%v sent=%d", err, base.sent)
	}
	if err := tr.SendBatch([]Frame{{Type: FrameMeshPacket}, {Type: FrameMeshPacket}}); err != nil || base.sent != 3 {
		t.Fatalf("SendBatch not delegated: err=%v sent=%d", err, base.sent)
	}
	if err := tr.Close(); err != nil || !base.closed {
		t.Fatalf("Close not delegated: err=%v closed=%v", err, base.closed)
	}
}
