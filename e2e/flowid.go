package e2e

import (
	"encoding/binary"
	"hash/fnv"
	"net"
	"net/netip"
)

// FlowIDFor derives a stable 32-bit flow label from a bidirectional 5-tuple.
// The endpoints are canonicalized so both directions map to the same label,
// which keeps per-flow lane affinity symmetric.
func FlowIDFor(proto uint8, a, b netip.AddrPort) uint32 {
	a = netip.AddrPortFrom(a.Addr().Unmap(), a.Port())
	b = netip.AddrPortFrom(b.Addr().Unmap(), b.Port())
	if compareAddrPort(a, b) > 0 {
		a, b = b, a
	}
	h := fnv.New32a()
	h.Write([]byte{proto, 0})
	writeAddrPort(h, a)
	h.Write([]byte{0})
	writeAddrPort(h, b)
	return h.Sum32()
}

// FlowIDForTuple is the net.IP/port convenience wrapper used by the data path.
func FlowIDForTuple(proto uint8, srcIP, dstIP net.IP, srcPort, dstPort uint16) uint32 {
	a, aok := netip.AddrFromSlice(srcIP)
	b, bok := netip.AddrFromSlice(dstIP)
	if !aok || !bok {
		return 0
	}
	return FlowIDFor(proto, netip.AddrPortFrom(a.Unmap(), srcPort), netip.AddrPortFrom(b.Unmap(), dstPort))
}

func compareAddrPort(a, b netip.AddrPort) int {
	if c := a.Addr().Compare(b.Addr()); c != 0 {
		return c
	}
	switch {
	case a.Port() < b.Port():
		return -1
	case a.Port() > b.Port():
		return 1
	default:
		return 0
	}
}

func writeAddrPort(h interface{ Write([]byte) (int, error) }, ap netip.AddrPort) {
	addr := ap.Addr()
	b := addr.AsSlice()
	h.Write(b)
	var port [2]byte
	binary.BigEndian.PutUint16(port[:], ap.Port())
	h.Write(port[:])
}
