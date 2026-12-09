package e2e

import (
	"encoding/binary"
	"errors"
	"net"
)

// DeliveryHeaderLen is the fixed IPv4 header in front of every sealed packet.
const DeliveryHeaderLen = 20

var (
	ErrDeliveryShort   = errors.New("e2e: delivery packet too short")
	ErrDeliveryVersion = errors.New("e2e: delivery header is not IPv4")
	ErrDeliveryProto   = errors.New("e2e: delivery header is not E2E")
	ErrDeliveryLen     = errors.New("e2e: delivery length mismatch")
	ErrDeliveryAddr    = errors.New("e2e: delivery address must be IPv4")
)

// BuildDelivery wraps a sealed payload in an IPv4 delivery header with
// protocol=E2E. src/dst are the ingress/owner EIPs.
func BuildDelivery(src, dst net.IP, payload []byte) ([]byte, error) {
	s4, d4 := src.To4(), dst.To4()
	if s4 == nil || d4 == nil {
		return nil, ErrDeliveryAddr
	}
	if len(payload) > 65535-DeliveryHeaderLen {
		return nil, ErrDeliveryLen
	}
	b := make([]byte, DeliveryHeaderLen+len(payload))
	b[0] = 0x45 // IPv4, IHL=5
	b[1] = 0
	binary.BigEndian.PutUint16(b[2:4], uint16(len(b)))
	binary.BigEndian.PutUint16(b[4:6], 0) // ID
	binary.BigEndian.PutUint16(b[6:8], 0) // flags/fragment
	b[8] = 64                             // TTL
	b[9] = ProtocolNumber
	binary.BigEndian.PutUint16(b[10:12], 0) // checksum placeholder
	copy(b[12:16], s4)
	copy(b[16:20], d4)
	binary.BigEndian.PutUint16(b[10:12], checksum(b[:DeliveryHeaderLen]))
	copy(b[DeliveryHeaderLen:], payload)
	return b, nil
}

// ParseDelivery validates the delivery header and returns its addresses and
// sealed payload. The header checksum is not enforced: transit may rewrite
// mutable fields (TTL/checksum) and the payload is authenticated by AEAD.
func ParseDelivery(pkt []byte) (src, dst net.IP, payload []byte, err error) {
	if len(pkt) < DeliveryHeaderLen {
		return nil, nil, nil, ErrDeliveryShort
	}
	if pkt[0]>>4 != 4 {
		return nil, nil, nil, ErrDeliveryVersion
	}
	ihl := int(pkt[0]&0x0f) * 4
	if ihl < DeliveryHeaderLen || ihl > len(pkt) {
		return nil, nil, nil, ErrDeliveryLen
	}
	total := int(binary.BigEndian.Uint16(pkt[2:4]))
	if total < ihl || total > len(pkt) {
		return nil, nil, nil, ErrDeliveryLen
	}
	if pkt[9] != ProtocolNumber {
		return nil, nil, nil, ErrDeliveryProto
	}
	src = net.IPv4(pkt[12], pkt[13], pkt[14], pkt[15]).To4()
	dst = net.IPv4(pkt[16], pkt[17], pkt[18], pkt[19]).To4()
	return src, dst, pkt[ihl:total], nil
}

// IsDelivery reports whether pkt starts with an E2E delivery header.
func IsDelivery(pkt []byte) bool {
	return len(pkt) >= DeliveryHeaderLen && pkt[0]>>4 == 4 && pkt[9] == ProtocolNumber
}

func checksum(hdr []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(hdr); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(hdr[i : i+2]))
	}
	if len(hdr)%2 == 1 {
		sum += uint32(hdr[len(hdr)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}
