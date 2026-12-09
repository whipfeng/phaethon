package mesh

import (
	"fmt"

	"phaethon/e2e"
	"phaethon/util"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// E2EProtocolNumber is the inner delivery protocol for sealed packets.
const E2EProtocolNumber tcpip.TransportProtocolNumber = e2e.ProtocolNumber

// e2eTunnelProtocol decapsulates sealed packets whose outer destination is the
// local EIP. Only the owner can decrypt; transit never registers this handler.
type e2eTunnelProtocol struct {
	localEIP tcpip.Address
	open     stack.E2EOpenFunc
}

func newE2ETunnelProtocol(localEIP tcpip.Address, open stack.E2EOpenFunc) stack.TunnelProtocol {
	return &e2eTunnelProtocol{localEIP: localEIP, open: open}
}

func (p *e2eTunnelProtocol) Number() tcpip.TransportProtocolNumber {
	return E2EProtocolNumber
}

func (p *e2eTunnelProtocol) ShouldDecapsulate(pkt *stack.PacketBuffer) bool {
	if p.localEIP.Len() == 0 || pkt.NetworkProtocolNumber != header.IPv4ProtocolNumber {
		return false
	}
	outer := header.IPv4(pkt.NetworkHeader().Slice())
	if len(outer) < header.IPv4MinimumSize {
		return false
	}
	return outer.DestinationAddress() == p.localEIP
}

func (p *e2eTunnelProtocol) Decapsulate(pkt *stack.PacketBuffer) *stack.PacketBuffer {
	if p.open == nil {
		return nil
	}
	outer := header.IPv4(pkt.NetworkHeader().Slice())
	if len(outer) < header.IPv4MinimumSize {
		return nil
	}
	buf := pkt.Data().ToBuffer()
	defer buf.Release()
	sealed := buf.Flatten()
	if len(sealed) == 0 {
		return nil
	}
	inner, ok := p.open(outer.SourceAddress(), sealed)
	if !ok {
		util.LogModuleWarn("e2e", "[E2E-TUNNEL] open failed from %s len=%d", outer.SourceAddress(), len(sealed))
		return nil
	}
	if len(inner) < header.IPv4MinimumSize {
		return nil // partial E2E fragment: wait for reassembly
	}
	innerPkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
		Payload:           buffer.MakeWithData(inner),
		IsForwardedPacket: false,
	})
	innerPkt.NetworkProtocolNumber = header.IPv4ProtocolNumber
	return innerPkt
}

// SetIPIPLegacyPolicy controls whether legacy plaintext IPIP payloads are
// admitted (E2E required allows only the handshake control flow).
func (n *Netstack) SetIPIPLegacyPolicy(f func(inner []byte) bool) {
	if n.ipipPolicy != nil {
		n.ipipPolicy.Set(f)
	}
}

// EnableE2E installs the seal hook and the proto-253 tunnel handler.
func (n *Netstack) EnableE2E(seal stack.E2ESealFunc, open stack.E2EOpenFunc) {
	if n == nil || n.ns == nil || n.meshSubnet == nil {
		return
	}
	n.ns.SetE2EHooks(seal, open)
	localEIP := CalculateEIP(n.meshSubnet)
	if localEIP == nil {
		return
	}
	n.ns.RegisterTunnelProtocol(newE2ETunnelProtocol(tcpip.AddrFrom4Slice(localEIP), open))
	util.LogModuleInfo("e2e", "[E2E] netstack hooks enabled localEIP=%s", localEIP)
}

// WriteE2EOuter writes already-sealed E2E parts as outer IPv4 packets to
// egressEIP. It is used by the first-packet queue and the keepalive path, which
// cannot go through the original packet's endpoint once the handshake
// completes.
func (n *Netstack) WriteE2EOuter(egressEIP tcpip.Address, parts []stack.E2ESealed) error {
	if n == nil || n.ns == nil || n.meshSubnet == nil {
		return fmt.Errorf("e2e outer: netstack not ready")
	}
	localIP := CalculateEIP(n.meshSubnet)
	if localIP == nil {
		return fmt.Errorf("e2e outer: local EIP unknown")
	}
	localEIP := tcpip.AddrFrom4Slice(localIP.To4())
	route, tcpErr := n.ns.FindRoute(0, tcpip.Address{}, egressEIP, header.IPv4ProtocolNumber, false)
	if tcpErr != nil {
		return fmt.Errorf("e2e outer: find route to %s: %v", egressEIP, tcpErr)
	}
	defer route.Release()
	for _, part := range parts {
		// WriteHeaderIncludedPacket parses the IP header from Data(), so the
		// full outer IPv4 header and the sealed payload travel together.
		full := make([]byte, header.IPv4MinimumSize+len(part.Payload))
		h := header.IPv4(full)
		h.Encode(&header.IPv4Fields{
			TotalLength: uint16(len(full)),
			TTL:         64,
			Protocol:    part.Proto,
			SrcAddr:     localEIP,
			DstAddr:     egressEIP,
		})
		h.SetChecksum(^h.CalculateChecksum())
		copy(full[header.IPv4MinimumSize:], part.Payload)

		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
			Payload: buffer.MakeWithData(full),
		})
		pkt.NetworkProtocolNumber = header.IPv4ProtocolNumber
		pkt.IsMeshOuter = true
		werr := route.WriteHeaderIncludedPacket(pkt)
		pkt.DecRef()
		if werr != nil {
			return fmt.Errorf("e2e outer: write: %v", werr)
		}
	}
	return nil
}
