package mesh

import (
	"phaethon/util"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// IPIPProtocolNumber is the IPIP protocol number (IP protocol 4).
const IPIPProtocolNumber tcpip.TransportProtocolNumber = 4

// ipipTunnelProtocol implements stack.TunnelProtocol for IPIP (protocol 4).
// It handles decapsulation of IPIP packets when the outer destination matches
// the local EIP (tunnel terminator).
type ipipTunnelProtocol struct {
	localEIP tcpip.Address
	policy   *ipipPolicy
}

// newIPIPTunnelProtocol creates a new IPIP tunnel protocol handler.
func newIPIPTunnelProtocol(localEIP tcpip.Address, policy *ipipPolicy) stack.TunnelProtocol {
	return &ipipTunnelProtocol{
		localEIP: localEIP,
		policy:   policy,
	}
}

// Number returns the IPIP protocol number (4).
func (p *ipipTunnelProtocol) Number() tcpip.TransportProtocolNumber {
	return IPIPProtocolNumber
}

// Decapsulate owns IPIP packets whose outer destination is the local EIP.
// Once claimed, an empty/malformed inner packet or a policy drop is consumed
// (silent drop): falling through would treat protocol 4 as an unknown L4
// protocol and emit ICMP protocol-unreachable for every dropped packet.
func (p *ipipTunnelProtocol) Decapsulate(pkt *stack.PacketBuffer) (*stack.PacketBuffer, stack.TunnelResult) {
	if p == nil || p.localEIP.Len() == 0 || pkt.NetworkProtocolNumber != header.IPv4ProtocolNumber {
		return nil, stack.TunnelResultUnhandled
	}

	outerIP := header.IPv4(pkt.NetworkHeader().Slice())
	if len(outerIP) < header.IPv4MinimumSize {
		return nil, stack.TunnelResultUnhandled
	}
	dstAddr := outerIP.DestinationAddress()
	if p.localEIP != dstAddr {
		return nil, stack.TunnelResultUnhandled
	}

	// Claimed from here on: any failure below drops the packet without an
	// ICMP error.
	innerBuffer := pkt.Data().ToBuffer()
	defer innerBuffer.Release()
	innerData := innerBuffer.Flatten()
	if len(innerData) == 0 {
		util.LogModuleDebug("ipip", "[IPIP-TUNNEL] Decapsulate: empty inner packet")
		return nil, stack.TunnelResultConsumed
	}

	innerIP := header.IPv4(innerData)
	if len(innerIP) < header.IPv4MinimumSize {
		util.LogModuleDebug("ipip", "[IPIP-TUNNEL] Decapsulate: inner IP header too short (len=%d)", len(innerIP))
		return nil, stack.TunnelResultConsumed
	}

	util.LogModuleDebug("ipip", "[IPIP-TUNNEL] Decapsulating: outer=%s->%s inner=%s->%s proto=%d len=%d",
		outerIP.SourceAddress(), outerIP.DestinationAddress(),
		innerIP.SourceAddress(), innerIP.DestinationAddress(),
		innerIP.TransportProtocol(), len(innerData))

	if p.policy != nil && !p.policy.Allow(innerData) {
		util.LogModuleInfo("ipip", "[IPIP-TUNNEL] legacy plaintext dropped (E2E required) from %s", outerIP.SourceAddress())
		return nil, stack.TunnelResultConsumed
	}

	// The inner packet is a complete IP packet (IP header + transport header +
	// data); it goes through the full HandlePacket flow like a normal packet.
	innerPkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
		Payload:           buffer.MakeWithData(innerData),
		IsForwardedPacket: false,
	})
	innerPkt.NetworkProtocolNumber = header.IPv4ProtocolNumber
	innerPkt.NICID = pkt.NICID
	util.LogModuleDebug("ipip", "[IPIP-TUNNEL] Decapsulate: innerData len=%d (complete IP packet, no link header)", len(innerData))
	return innerPkt, stack.TunnelResultDelivered
}
