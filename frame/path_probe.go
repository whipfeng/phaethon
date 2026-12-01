package frame

import "encoding/binary"

// Path MTU probe frame codec (docs/plans/mesh-pmtu-mtu1300-design.md §12.3).
//
// A FramePathProbe payload is {seq u32, size u16, padding zero-filled to the
// candidate byte count}. The prober pads the payload so the resulting sealed
// datagram lands exactly at the candidate path MTU; the receiver only needs
// seq + size, so the padding is meaningless on decode and is simply ignored.
// A FramePathProbeAck carries just {seq u32, size u16} — the original probe is
// echoed so the sender can confirm the peer received that size.
const PathProbeHeaderSize = 6 // seq(4) + size(2)

// EncodePathProbe builds a FramePathProbe payload whose total length is
// payloadTotal bytes (header plus zero padding). Values below
// PathProbeHeaderSize are clamped up so the fixed header always fits.
func EncodePathProbe(seq uint32, candidate uint16, payloadTotal int) []byte {
	if payloadTotal < PathProbeHeaderSize {
		payloadTotal = PathProbeHeaderSize
	}
	buf := make([]byte, payloadTotal)
	binary.BigEndian.PutUint32(buf[0:4], seq)
	binary.BigEndian.PutUint16(buf[4:6], candidate)
	return buf
}

// ParsePathProbe decodes a FramePathProbe payload. Trailing padding is ignored;
// ok is false when the payload is too short to hold the fixed header.
func ParsePathProbe(payload []byte) (seq uint32, candidate uint16, ok bool) {
	if len(payload) < PathProbeHeaderSize {
		return 0, 0, false
	}
	return binary.BigEndian.Uint32(payload[0:4]), binary.BigEndian.Uint16(payload[4:6]), true
}

// EncodePathProbeAck builds a FramePathProbeAck payload echoing seq + size.
func EncodePathProbeAck(seq uint32, candidate uint16) []byte {
	buf := make([]byte, PathProbeHeaderSize)
	binary.BigEndian.PutUint32(buf[0:4], seq)
	binary.BigEndian.PutUint16(buf[4:6], candidate)
	return buf
}

// ParsePathProbeAck decodes a FramePathProbeAck payload.
func ParsePathProbeAck(payload []byte) (seq uint32, candidate uint16, ok bool) {
	return ParsePathProbe(payload)
}
