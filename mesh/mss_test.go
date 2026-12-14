package mesh

import (
	"encoding/binary"
	"net"
	"testing"
)

func TestClampTCPSMSSIPv4(t *testing.T) {
	pkt := buildIPv4SYN(t, 1460)
	if !checksumValid(t, pkt, false) {
		t.Fatal("input checksum invalid")
	}
	if !ClampTCPSMSS(pkt, 1400) {
		t.Fatal("expected clamp")
	}
	if got := tcpMSSOption(pkt, 20); got != 1360 {
		t.Fatalf("mss = %d, want 1360", got)
	}
	if !checksumValid(t, pkt, false) {
		t.Fatal("checksum invalid after clamp")
	}
}

func TestClampTCPSMSSIPv4NoOpWhenSmaller(t *testing.T) {
	pkt := buildIPv4SYN(t, 1200)
	before := append([]byte(nil), pkt...)
	if ClampTCPSMSS(pkt, 1400) {
		t.Fatal("did not expect clamp")
	}
	if string(before) != string(pkt) {
		t.Fatal("packet changed")
	}
}

func TestClampTCPSMSSIgnoresNonSYN(t *testing.T) {
	pkt := buildIPv4SYN(t, 1460)
	pkt[33] = 0x10 // ACK only
	before := append([]byte(nil), pkt...)
	if ClampTCPSMSS(pkt, 1400) {
		t.Fatal("did not expect clamp")
	}
	if string(before) != string(pkt) {
		t.Fatal("packet changed")
	}
}

func TestClampTCPSMSSIPv6(t *testing.T) {
	pkt := buildIPv6SYN(t, 1440)
	if !checksumValid(t, pkt, true) {
		t.Fatal("input checksum invalid")
	}
	if !ClampTCPSMSS(pkt, 1400) {
		t.Fatal("expected clamp")
	}
	if got := tcpMSSOption(pkt, 40); got != 1340 {
		t.Fatalf("mss = %d, want 1340", got)
	}
	if !checksumValid(t, pkt, true) {
		t.Fatal("checksum invalid after clamp")
	}
}

func TestClampTCPSMSSShortPacket(t *testing.T) {
	for _, p := range [][]byte{nil, {0x45}, {0x60}, make([]byte, 39)} {
		if ClampTCPSMSS(p, 1400) {
			t.Fatalf("unexpected clamp for len=%d", len(p))
		}
	}
}

func buildIPv4SYN(t *testing.T, mss uint16) []byte {
	t.Helper()
	opts := tcpSYNOptions(mss)
	tcpLen := 20 + len(opts)
	pkt := make([]byte, 20+tcpLen)
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	pkt[8] = 64
	pkt[9] = 6
	copy(pkt[12:16], net.IPv4(192, 168, 1, 2).To4())
	copy(pkt[16:20], net.IPv4(10, 193, 131, 25).To4())
	binary.BigEndian.PutUint16(pkt[10:12], testIPv4HeaderChecksum(pkt[:20]))

	tcp := pkt[20:]
	fillSYNTCP(tcp, tcpLen)
	copy(tcp[20:], opts)
	binary.BigEndian.PutUint16(tcp[16:18], pseudoChecksum(pkt[12:20], tcp))
	return pkt
}

func buildIPv6SYN(t *testing.T, mss uint16) []byte {
	t.Helper()
	opts := tcpSYNOptions(mss)
	tcpLen := 20 + len(opts)
	pkt := make([]byte, 40+tcpLen)
	pkt[0] = 0x60
	binary.BigEndian.PutUint16(pkt[4:6], uint16(tcpLen))
	pkt[6] = 6
	pkt[7] = 64
	copy(pkt[8:24], net.ParseIP("2001:db8::1").To16())
	copy(pkt[24:40], net.ParseIP("2001:db8::2").To16())

	tcp := pkt[40:]
	fillSYNTCP(tcp, tcpLen)
	copy(tcp[20:], opts)
	binary.BigEndian.PutUint16(tcp[16:18], pseudoChecksum(pkt[8:40], tcp))
	return pkt
}

func tcpSYNOptions(mss uint16) []byte {
	return []byte{2, 4, byte(mss >> 8), byte(mss), 1, 1, 4, 2}
}

func fillSYNTCP(tcp []byte, tcpLen int) {
	binary.BigEndian.PutUint16(tcp[0:2], 40000)
	binary.BigEndian.PutUint16(tcp[2:4], 443)
	tcp[12] = byte(tcpLen/4) << 4
	tcp[13] = 0x02
	binary.BigEndian.PutUint16(tcp[14:16], 65535)
}

func testIPv4HeaderChecksum(h []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(h); i += 2 {
		sum += uint32(h[i])<<8 | uint32(h[i+1])
	}
	for sum > 0xffff {
		sum = (sum >> 16) + (sum & 0xffff)
	}
	return ^uint16(sum)
}

// pseudoChecksum computes a TCP checksum over the pseudo-header (addresses +
// protocol + length) and the segment, with the checksum field already zeroed.
func pseudoChecksum(addrs, seg []byte) uint16 {
	sum := uint32(6) + uint32(len(seg))
	sum = addWords(sum, addrs)
	sum = addWords(sum, seg)
	for sum > 0xffff {
		sum = (sum >> 16) + (sum & 0xffff)
	}
	return ^uint16(sum)
}

func addWords(sum uint32, b []byte) uint32 {
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	return sum
}

// checksumValid sums the pseudo-header and segment including the checksum
// field; a correct checksum makes the folded sum 0xffff.
func checksumValid(t *testing.T, pkt []byte, v6 bool) bool {
	t.Helper()
	var addrs, seg []byte
	if v6 {
		addrs, seg = pkt[8:40], pkt[40:]
	} else {
		hdr := int(pkt[0]&0x0f) * 4
		addrs, seg = pkt[12:20], pkt[hdr:]
	}
	sum := uint32(6) + uint32(len(seg))
	sum = addWords(sum, addrs)
	sum = addWords(sum, seg)
	for sum > 0xffff {
		sum = (sum >> 16) + (sum & 0xffff)
	}
	return sum == 0xffff
}

func tcpMSSOption(pkt []byte, tcpOff int) int {
	tcp := pkt[tcpOff:]
	dataOff := int(tcp[12]>>4) * 4
	for i := 20; i < dataOff; {
		switch tcp[i] {
		case 0:
			return -1
		case 1:
			i++
			continue
		}
		if i+1 >= dataOff {
			return -1
		}
		l := int(tcp[i+1])
		if l < 2 || i+l > dataOff {
			return -1
		}
		if tcp[i] == 2 && l == 4 {
			return int(tcp[i+2])<<8 | int(tcp[i+3])
		}
		i += l
	}
	return -1
}
