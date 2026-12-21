package dialer

import (
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/stack"

	"phaethon/config"
	"phaethon/mesh"
)

type fallbackFakeDialer struct {
	calls atomic.Int32
	addr  string
	port  int
	err   error
}

func (f *fallbackFakeDialer) Dial(addr string, port int) (net.Conn, error) {
	f.calls.Add(1)
	f.addr, f.port = addr, port
	if f.err != nil {
		return nil, f.err
	}
	conn, peer := net.Pipe()
	_ = peer.Close()
	return conn, nil
}

func (f *fallbackFakeDialer) ServerAddr() (string, int) { return "", 0 }

func mustTestSubnet(t *testing.T) *net.IPNet {
	t.Helper()
	_, subnet, err := net.ParseCIDR("198.51.100.0/24")
	if err != nil {
		t.Fatalf("parse subnet: %v", err)
	}
	return subnet
}

// installV2Globals overrides the three v2 globals for one subtest and restores
// them afterwards. Tests in this package are sequential (no t.Parallel).
func installV2Globals(t *testing.T,
	lookup func(string) (tcpip.NICID, *net.IPNet, uint16, bool),
	dial func(string, string, func() stack.RouteDecision) (net.Conn, error),
	dns func(string, net.IP) ([]net.IP, error),
) {
	t.Helper()
	oldLookup, oldDial, oldDNS := mesh.V2RouteLookup, GlobalNetstackDialV2Func, GlobalRemoteDNSResolverFunc
	mesh.V2RouteLookup, GlobalNetstackDialV2Func, GlobalRemoteDNSResolverFunc = lookup, dial, dns
	t.Cleanup(func() {
		mesh.V2RouteLookup, GlobalNetstackDialV2Func, GlobalRemoteDNSResolverFunc = oldLookup, oldDial, oldDNS
	})
}

func v2DialRecorder(calls *atomic.Int32) func(string, string, func() stack.RouteDecision) (net.Conn, error) {
	return func(network, addr string, _ func() stack.RouteDecision) (net.Conn, error) {
		calls.Add(1)
		conn, peer := net.Pipe()
		_ = peer.Close()
		return conn, nil
	}
}

func TestMeshAwareDialerV2FallbackToV1(t *testing.T) {
	subnet := mustTestSubnet(t)
	lookupOK := func(string) (tcpip.NICID, *net.IPNet, uint16, bool) { return 7, subnet, 1280, true }
	lookupDown := func(string) (tcpip.NICID, *net.IPNet, uint16, bool) { return 0, nil, 0, false }
	lookupZeroNIC := func(string) (tcpip.NICID, *net.IPNet, uint16, bool) { return 0, subnet, 1280, true }

	tests := []struct {
		name         string
		dst          string
		lookup       func(string) (tcpip.NICID, *net.IPNet, uint16, bool)
		dial         func(string, string, func() stack.RouteDecision) (net.Conn, error)
		dns          func(string, net.IP) ([]net.IP, error)
		wantFallback bool
	}{
		{name: "lookup-not-ready", dst: "1.2.3.4", lookup: lookupDown, wantFallback: true},
		{name: "lookup-nil", dst: "1.2.3.4", lookup: nil, wantFallback: true},
		{name: "link-nic-id-zero", dst: "1.2.3.4", lookup: lookupZeroNIC, wantFallback: true},
		{name: "v2-netstack-not-initialized", dst: "1.2.3.4", lookup: lookupOK, wantFallback: true},
		{name: "remote-dns-not-initialized", dst: "example.com", lookup: lookupOK, dial: v2DialRecorder(new(atomic.Int32)), wantFallback: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			installV2Globals(t, tc.lookup, tc.dial, tc.dns)
			underlying := &fallbackFakeDialer{}
			d := &meshAwareDialer{proxy: &config.Proxy{Name: "P"}, underlying: underlying}
			before := V2FallbackCount()

			conn, err := d.Dial(tc.dst, 443)
			if err != nil {
				t.Fatalf("Dial returned error: %v", err)
			}
			defer conn.Close()

			if got := underlying.calls.Load(); got != 1 || !tc.wantFallback {
				t.Fatalf("underlying calls = %d, want 1 (fallback)", got)
			}
			if underlying.addr != tc.dst || underlying.port != 443 {
				t.Fatalf("underlying dst = %s:%d, want %s:443", underlying.addr, underlying.port, tc.dst)
			}
			if got := V2FallbackCount(); got != before+1 {
				t.Fatalf("V2FallbackCount = %d, want %d", got, before+1)
			}
		})
	}
}

func TestMeshAwareDialerV2SuccessDoesNotFallback(t *testing.T) {
	subnet := mustTestSubnet(t)
	lookupOK := func(string) (tcpip.NICID, *net.IPNet, uint16, bool) { return 7, subnet, 1280, true }
	var v2Calls atomic.Int32
	installV2Globals(t, lookupOK, v2DialRecorder(&v2Calls), nil)

	underlying := &fallbackFakeDialer{}
	d := &meshAwareDialer{proxy: &config.Proxy{Name: "P"}, underlying: underlying}

	conn, err := d.Dial("1.2.3.4", 443)
	if err != nil {
		t.Fatalf("Dial returned error: %v", err)
	}
	conn.Close()

	if v2Calls.Load() != 1 {
		t.Fatalf("v2 dial calls = %d, want 1", v2Calls.Load())
	}
	if got := underlying.calls.Load(); got != 0 {
		t.Fatalf("underlying calls = %d, want 0", got)
	}
}

func TestMeshAwareDialerFallbackErrorPropagates(t *testing.T) {
	lookupDown := func(string) (tcpip.NICID, *net.IPNet, uint16, bool) { return 0, nil, 0, false }
	installV2Globals(t, lookupDown, v2DialRecorder(new(atomic.Int32)), nil)

	underlying := &fallbackFakeDialer{err: errors.New("v1 boom")}
	d := &meshAwareDialer{proxy: &config.Proxy{Name: "P"}, underlying: underlying}

	conn, err := d.Dial("1.2.3.4", 443)
	if err == nil || conn != nil {
		t.Fatalf("Dial = (%v, %v), want (nil, error)", conn, err)
	}
	if !strings.Contains(err.Error(), "v1 fallback after v2 peer-link-not-ready") || !strings.Contains(err.Error(), "v1 boom") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// Remote DNS resolution failures are end-to-end failures, not a readiness
// problem; they must not silently retry through v1.
func TestMeshAwareDialerV2DNSFailureDoesNotFallback(t *testing.T) {
	subnet := mustTestSubnet(t)
	lookupOK := func(string) (tcpip.NICID, *net.IPNet, uint16, bool) { return 7, subnet, 1280, true }
	dnsFail := func(string, net.IP) ([]net.IP, error) { return nil, errors.New("dns boom") }
	var v2Calls atomic.Int32
	installV2Globals(t, lookupOK, v2DialRecorder(&v2Calls), dnsFail)

	underlying := &fallbackFakeDialer{}
	d := &meshAwareDialer{proxy: &config.Proxy{Name: "P"}, underlying: underlying}

	conn, err := d.Dial("example.com", 443)
	if err == nil || conn != nil {
		t.Fatalf("Dial = (%v, %v), want (nil, error)", conn, err)
	}
	if underlying.calls.Load() != 0 {
		t.Fatalf("underlying calls = %d, want 0", underlying.calls.Load())
	}
}

// A v2 dial that reaches the peer but fails end-to-end must surface the error;
// retrying through v1 would duplicate the attempt and mask the real failure.
func TestMeshAwareDialerV2DialErrorDoesNotFallback(t *testing.T) {
	subnet := mustTestSubnet(t)
	lookupOK := func(string) (tcpip.NICID, *net.IPNet, uint16, bool) { return 7, subnet, 1280, true }
	dialFail := func(string, string, func() stack.RouteDecision) (net.Conn, error) {
		return nil, errors.New("v2 connect boom")
	}
	installV2Globals(t, lookupOK, dialFail, nil)

	underlying := &fallbackFakeDialer{}
	d := &meshAwareDialer{proxy: &config.Proxy{Name: "P"}, underlying: underlying}

	conn, err := d.Dial("1.2.3.4", 443)
	if err == nil || conn != nil {
		t.Fatalf("Dial = (%v, %v), want (nil, error)", conn, err)
	}
	if underlying.calls.Load() != 0 {
		t.Fatalf("underlying calls = %d, want 0", underlying.calls.Load())
	}
}
