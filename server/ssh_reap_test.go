package server

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// fakeKeepaliveConn simulates a peer that never answers a global request unless
// reply is true. With blockSend set the probe blocks forever, modelling a dead
// network path: the SSH mux cannot write/await a reply, so only the reply
// timeout can end it.
type fakeKeepaliveConn struct {
	reply     bool
	blockSend bool

	closeOnce sync.Once
	closed    chan struct{}
}

func newFakeKeepaliveConn(reply, blockSend bool) *fakeKeepaliveConn {
	return &fakeKeepaliveConn{reply: reply, blockSend: blockSend, closed: make(chan struct{})}
}

func (f *fakeKeepaliveConn) SendRequest(name string, wantReply bool, payload []byte) (bool, []byte, error) {
	if f.blockSend {
		select {} // never returns: no transport progress
	}
	return f.reply, nil, nil
}

func (f *fakeKeepaliveConn) Close() error {
	f.closeOnce.Do(func() { close(f.closed) })
	return nil
}

func (f *fakeKeepaliveConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }

// TestSSHKeepaliveClosesSilentPeer locks the fix for leaked sessions: when the
// client disappears without FIN/RST the probe must give up after the reply
// timeout and close the connection (which in turn reaps the session process).
func TestSSHKeepaliveClosesSilentPeer(t *testing.T) {
	oldInterval, oldTimeout := sshKeepaliveInterval, sshKeepaliveTimeout
	sshKeepaliveInterval, sshKeepaliveTimeout = 10*time.Millisecond, 50*time.Millisecond
	defer func() { sshKeepaliveInterval, sshKeepaliveTimeout = oldInterval, oldTimeout }()

	conn := newFakeKeepaliveConn(false, true)
	stop := startSSHKeepalive(conn)
	defer stop()

	select {
	case <-conn.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("keepalive did not close a silent connection")
	}
}

// TestSSHKeepaliveKeepsLivePeer verifies the probe never tears down a peer that
// answers, otherwise idle interactive sessions would be killed.
func TestSSHKeepaliveKeepsLivePeer(t *testing.T) {
	oldInterval, oldTimeout := sshKeepaliveInterval, sshKeepaliveTimeout
	sshKeepaliveInterval, sshKeepaliveTimeout = 5*time.Millisecond, 500*time.Millisecond
	defer func() { sshKeepaliveInterval, sshKeepaliveTimeout = oldInterval, oldTimeout }()

	conn := newFakeKeepaliveConn(true, false)
	stop := startSSHKeepalive(conn)
	defer stop()

	select {
	case <-conn.closed:
		t.Fatal("keepalive closed a live connection")
	case <-time.After(150 * time.Millisecond):
		// Several probe rounds elapsed; connection must still be open.
	}
}

// fakeSessionProc blocks until Kill is called, standing in for a shell that
// does not exit when the SSH channel closes.
type fakeSessionProc struct {
	closed chan struct{}
	once   sync.Once
}

func newFakeSessionProc() *fakeSessionProc { return &fakeSessionProc{closed: make(chan struct{})} }

func (p *fakeSessionProc) Read(b []byte) (int, error) {
	<-p.closed
	return 0, io.EOF
}
func (p *fakeSessionProc) Write(b []byte) (int, error) { return len(b), nil }
func (p *fakeSessionProc) Wait() error                 { <-p.closed; return nil }
func (p *fakeSessionProc) Kill()                       { p.once.Do(func() { close(p.closed) }) }
func (p *fakeSessionProc) CloseStdin()                 {}
func (p *fakeSessionProc) CloseIO()                    {}
func (p *fakeSessionProc) Resize(cols, rows uint32)    {}

type fakeSSHChannel struct{}

func (fakeSSHChannel) Read(p []byte) (int, error)                     { return 0, io.EOF }
func (fakeSSHChannel) Write(p []byte) (int, error)                    { return len(p), nil }
func (fakeSSHChannel) Close() error                                   { return nil }
func (fakeSSHChannel) CloseWrite() error                              { return nil }
func (fakeSSHChannel) SendRequest(string, bool, []byte) (bool, error) { return false, nil }
func (fakeSSHChannel) Stderr() io.ReadWriter                          { return nopReadWriteCloser{} }

type nopReadWriteCloser struct{}

func (nopReadWriteCloser) Read(p []byte) (int, error)  { return 0, io.EOF }
func (nopReadWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopReadWriteCloser) Close() error                { return nil }

var _ ssh.Channel = fakeSSHChannel{}

// TestRunSessionKillsProcOnConnClose locks the second half of the fix: a
// running session must terminate its process when the connection dies, because
// closing the SSH channel alone leaves the shell (and tmux attach) blocked in
// Wait forever.
func TestRunSessionKillsProcOnConnClose(t *testing.T) {
	proc := newFakeSessionProc()
	connDone := make(chan struct{})

	finished := make(chan struct{})
	go func() {
		runSession(fakeSSHChannel{}, proc, true, connDone)
		close(finished)
	}()

	select {
	case <-finished:
		t.Fatal("runSession returned before the connection closed")
	case <-time.After(100 * time.Millisecond):
	}

	close(connDone)

	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("runSession did not terminate the process after the connection closed")
	}
}
