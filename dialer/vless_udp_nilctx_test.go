package dialer

import (
	"net"
	"testing"

	"phaethon/config"
)

// Regression: DialPacket (used by UDP forwarding) passes a nil context into the
// REALITY uTLS handshake, whose context.WithCancel(nil) panics and takes down
// the whole worker.
func TestVLESSRealityUDPDialNilContextDoesNotPanic(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	p := &config.Proxy{
		Type:   config.ProxyVLESS,
		Server: "127.0.0.1",
		Port:   ln.Addr().(*net.TCPAddr).Port,
		UUID:   "11111111-2222-3333-4444-555555555555",
		Cipher: "reality",
		Sni:    "example.com",
		Flow:   "xtls-rprx-vision",
		RealityOpts: map[string]string{
			"public-key": "jNXHt1yRo0vDuchQlIP6Z0ZvjT3KtzVI-T4E7RoLJS0",
			"short-id":   "2edcfbb7",
		},
	}
	d := &VLESSDialer{BaseDialer: BaseDialer{Proxy: p}}

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("DialPacket panicked: %v", r)
		}
	}()
	pc, err := d.DialPacket()
	if err == nil {
		pc.Close()
		t.Fatal("expected handshake error from closed listener")
	}
}
