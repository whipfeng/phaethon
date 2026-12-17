package mesh

import (
	"testing"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// Tunnel decapsulation ownership: a handler that claims a packet must return
// Consumed when it cannot produce an inner packet (partial fragment, keepalive,
// policy drop) so the stack does not emit an ICMP protocol-unreachable.

func buildTunnelPacket(t *testing.T, proto uint8, src, dst tcpip.Address, payload []byte) *stack.PacketBuffer {
	t.Helper()
	raw := make([]byte, header.IPv4MinimumSize+len(payload))
	ip := header.IPv4(raw)
	ip.Encode(&header.IPv4Fields{
		TotalLength: uint16(len(raw)),
		TTL:         64,
		Protocol:    proto,
		SrcAddr:     src,
		DstAddr:     dst,
	})
	ip.SetChecksum(^ip.CalculateChecksum())
	copy(ip.Payload(), payload)
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(raw)})
	pkt.NetworkProtocolNumber = header.IPv4ProtocolNumber
	pkt.NICID = 7
	if _, ok := pkt.NetworkHeader().Consume(header.IPv4MinimumSize); !ok {
		t.Fatal("consume IPv4 network header")
	}
	return pkt
}

func TestE2ETunnelDispositions(t *testing.T) {
	local := tcpip.AddrFrom4([4]byte{100, 79, 0, 4})
	peer := tcpip.AddrFrom4([4]byte{100, 79, 0, 5})
	inner := make([]byte, header.IPv4MinimumSize)
	inner[0] = 0x45

	p := &e2eTunnelProtocol{
		localEIP: local,
		open: func(tcpip.Address, []byte) ([]byte, bool) {
			return inner, true
		},
	}

	// Not addressed to the local EIP: the handler must decline the packet.
	pkt := buildTunnelPacket(t, uint8(E2EProtocolNumber), peer, peer, nil)
	got, res := p.Decapsulate(pkt)
	pkt.DecRef()
	if res != stack.TunnelResultUnhandled || got != nil {
		t.Fatalf("wrong dst: inner=%v result=%d, want unhandled", got, res)
	}

	// Claimed but authentication/reassembly failed: consume silently.
	p.open = func(tcpip.Address, []byte) ([]byte, bool) { return nil, false }
	pkt = buildTunnelPacket(t, uint8(E2EProtocolNumber), peer, local, []byte{1, 2, 3})
	got, res = p.Decapsulate(pkt)
	pkt.DecRef()
	if res != stack.TunnelResultConsumed || got != nil {
		t.Fatalf("open failed: inner=%v result=%d, want consumed", got, res)
	}

	// Keepalive / partial fragment: decrypted payload has no inner IPv4 header.
	p.open = func(tcpip.Address, []byte) ([]byte, bool) { return nil, true }
	pkt = buildTunnelPacket(t, uint8(E2EProtocolNumber), peer, local, []byte{1})
	got, res = p.Decapsulate(pkt)
	pkt.DecRef()
	if res != stack.TunnelResultConsumed || got != nil {
		t.Fatalf("no inner header: inner=%v result=%d, want consumed", got, res)
	}

	// Complete inner packet: deliver it and preserve the NIC context.
	p.open = func(tcpip.Address, []byte) ([]byte, bool) { return inner, true }
	pkt = buildTunnelPacket(t, uint8(E2EProtocolNumber), peer, local, []byte{1})
	got, res = p.Decapsulate(pkt)
	pkt.DecRef()
	if res != stack.TunnelResultDelivered || got == nil {
		t.Fatalf("delivered: inner=%v result=%d, want delivered", got, res)
	}
	if got.NICID != 7 {
		t.Fatalf("inner NICID=%d want 7", got.NICID)
	}
	got.DecRef()
}

func TestIPIPTunnelDispositions(t *testing.T) {
	local := tcpip.AddrFrom4([4]byte{100, 79, 0, 4})
	peer := tcpip.AddrFrom4([4]byte{100, 79, 0, 5})
	inner := make([]byte, header.IPv4MinimumSize)
	inner[0] = 0x45

	policy := &ipipPolicy{}
	p := newIPIPTunnelProtocol(local, policy)

	pkt := buildTunnelPacket(t, uint8(IPIPProtocolNumber), peer, peer, inner)
	got, res := p.Decapsulate(pkt)
	pkt.DecRef()
	if res != stack.TunnelResultUnhandled || got != nil {
		t.Fatalf("wrong dst: inner=%v result=%d, want unhandled", got, res)
	}

	pkt = buildTunnelPacket(t, uint8(IPIPProtocolNumber), peer, local, nil)
	got, res = p.Decapsulate(pkt)
	pkt.DecRef()
	if res != stack.TunnelResultConsumed || got != nil {
		t.Fatalf("empty inner: inner=%v result=%d, want consumed", got, res)
	}

	policy.Set(func([]byte) bool { return false })
	pkt = buildTunnelPacket(t, uint8(IPIPProtocolNumber), peer, local, inner)
	got, res = p.Decapsulate(pkt)
	pkt.DecRef()
	if res != stack.TunnelResultConsumed || got != nil {
		t.Fatalf("policy drop: inner=%v result=%d, want consumed", got, res)
	}

	policy.Set(nil)
	pkt = buildTunnelPacket(t, uint8(IPIPProtocolNumber), peer, local, inner)
	got, res = p.Decapsulate(pkt)
	pkt.DecRef()
	if res != stack.TunnelResultDelivered || got == nil {
		t.Fatalf("delivered: inner=%v result=%d, want delivered", got, res)
	}
	if got.NICID != 7 {
		t.Fatalf("inner NICID=%d want 7", got.NICID)
	}
	got.DecRef()
}
