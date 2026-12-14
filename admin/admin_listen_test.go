package admin

import (
	"errors"
	"net"
	"testing"
)

type fakeListener struct{ addr net.Addr }

func (l *fakeListener) Accept() (net.Conn, error) { return nil, errors.New("not implemented") }
func (l *fakeListener) Close() error              { return nil }
func (l *fakeListener) Addr() net.Addr            { return l.addr }

type fakeAddr string

func (a fakeAddr) Network() string { return "tcp" }
func (a fakeAddr) String() string  { return string(a) }

func okListener(network, addr string) (net.Listener, error) {
	return &fakeListener{addr: fakeAddr(addr)}, nil
}

// realAddrInUseErr produces the platform's genuine port-in-use error by
// binding a loopback port twice, so the test does not hardcode an errno.
func realAddrInUseErr(t *testing.T) error {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen probe: %v", err)
	}
	defer ln.Close()
	_, err = net.Listen("tcp", ln.Addr().String())
	if err == nil {
		t.Fatal("expected second bind to fail")
	}
	if !isAddrInUse(err) {
		t.Fatalf("isAddrInUse did not recognize %v", err)
	}
	return err
}

func TestListenAdminConsoleKeepsFreeAddr(t *testing.T) {
	ln, addr, err := listenAdminConsole("0.0.0.0:39999", okListener)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ln == nil || addr != "0.0.0.0:39999" {
		t.Fatalf("got ln=%v addr=%q", ln, addr)
	}
}

func TestListenAdminConsoleFallsBackOnDefaultPort(t *testing.T) {
	busy := realAddrInUseErr(t)
	var calls []string
	listen := func(network, addr string) (net.Listener, error) {
		calls = append(calls, addr)
		if addr == "0.0.0.0:39999" {
			return nil, busy
		}
		return okListener(network, addr)
	}
	ln, addr, err := listenAdminConsole("0.0.0.0:39999", listen)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ln == nil || addr != "0.0.0.0:39998" {
		t.Fatalf("got ln=%v addr=%q, want fallback to :39998", ln, addr)
	}
	if len(calls) != 2 {
		t.Fatalf("expected two bind attempts, got %v", calls)
	}
}

func TestListenAdminConsoleKeepsHostOnFallback(t *testing.T) {
	busy := realAddrInUseErr(t)
	for _, tc := range []struct{ in, want string }{
		{"127.0.0.1:39999", "127.0.0.1:39998"},
		{":39999", ":39998"},
	} {
		in := tc.in
		listen := func(network, addr string) (net.Listener, error) {
			if addr == in {
				return nil, busy
			}
			return okListener(network, addr)
		}
		_, addr, err := listenAdminConsole(in, listen)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", in, err)
		}
		if addr != tc.want {
			t.Fatalf("%s: got %q, want %q", in, addr, tc.want)
		}
	}
}

func TestListenAdminConsoleExplicitPortFailsFast(t *testing.T) {
	busy := realAddrInUseErr(t)
	var calls []string
	listen := func(network, addr string) (net.Listener, error) {
		calls = append(calls, addr)
		return nil, busy
	}
	_, addr, err := listenAdminConsole("0.0.0.0:40000", listen)
	if err == nil {
		t.Fatal("expected error for explicit busy port")
	}
	if addr != "" {
		t.Fatalf("expected empty addr, got %q", addr)
	}
	if len(calls) != 1 {
		t.Fatalf("explicit port must not retry, calls=%v", calls)
	}
}

func TestListenAdminConsoleExhaustsFallbackRange(t *testing.T) {
	busy := realAddrInUseErr(t)
	var calls []string
	listen := func(network, addr string) (net.Listener, error) {
		calls = append(calls, addr)
		return nil, busy
	}
	if _, _, err := listenAdminConsole("0.0.0.0:39999", listen); err == nil {
		t.Fatal("expected error when all fallback ports are busy")
	}
	if len(calls) != 1+adminPortFallbackTries {
		t.Fatalf("expected %d attempts, got %d: %v", 1+adminPortFallbackTries, len(calls), calls)
	}
}

func TestListenAdminConsoleNonBusyErrorFailsFast(t *testing.T) {
	boom := errors.New("boom")
	var calls []string
	listen := func(network, addr string) (net.Listener, error) {
		calls = append(calls, addr)
		return nil, boom
	}
	if _, _, err := listenAdminConsole("0.0.0.0:39999", listen); !errors.Is(err, boom) {
		t.Fatalf("expected original error, got %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("non-busy error must not retry, calls=%v", calls)
	}
}
