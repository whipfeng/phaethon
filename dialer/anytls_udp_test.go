package dialer

import (
	"testing"

	"phaethon/config"
)

// AnyTLS exposes UDP through the protocol's UoT path; the UDP dialer factory
// must return the AnyTLS dialer instead of the unsupported stub.
func TestAnyTLSUDPDialerRegistered(t *testing.T) {
	d := NewUDPDialer(&config.Proxy{Type: config.ProxyANYTLS, Server: "127.0.0.1", Port: 443})
	if _, ok := d.(*AnyTLSDialer); !ok {
		t.Fatalf("NewUDPDialer(ANYTLS) = %T, want *AnyTLSDialer", d)
	}
}
