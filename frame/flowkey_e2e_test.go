package frame

import (
	"encoding/binary"
	"testing"
)

func sealedPacket(flowID uint32, version, hdrLen byte) []byte {
	b := make([]byte, 20+20+8)
	b[0] = 0x45
	binary.BigEndian.PutUint16(b[2:4], uint16(len(b)))
	b[9] = 253
	copy(b[12:16], []byte{100, 3, 0, 2})
	copy(b[16:20], []byte{100, 2, 0, 3})
	b[20] = version
	b[21] = 0
	b[22] = hdrLen
	b[23] = 0
	binary.BigEndian.PutUint32(b[24:28], 0x11223344) // session index
	binary.BigEndian.PutUint32(b[28:32], flowID)
	binary.BigEndian.PutUint64(b[32:40], 1)
	return b
}

func TestFlowHashUsesE2EFlowID(t *testing.T) {
	a1 := sealedPacket(0xaaaa, 1, 20)
	a2 := sealedPacket(0xaaaa, 1, 20)
	b := sealedPacket(0xbbbb, 1, 20)

	if FlowHash(1, a1) != FlowHash(1, a2) {
		t.Fatal("same FlowID hashed differently")
	}
	if FlowHash(1, a1) == FlowHash(1, b) {
		t.Fatal("different FlowIDs collapsed onto one hash")
	}
	if FlowHash(1, a1) == FlowHash(2, a1) {
		t.Fatal("salt did not affect the hash")
	}

	// Unknown version / bad header length must fall back to the outer header,
	// which is shared: distinct hidden flows intentionally collide there.
	if FlowHash(1, sealedPacket(0xaaaa, 2, 20)) != FlowHash(1, sealedPacket(0xbbbb, 2, 20)) {
		t.Fatal("invalid version should fall back to outer hash")
	}
	if FlowHash(1, sealedPacket(0xaaaa, 1, 10)) != FlowHash(1, sealedPacket(0xbbbb, 1, 10)) {
		t.Fatal("bad hdrLen should fall back to outer hash")
	}
}

func TestFlowHashIgnoresTruncatedE2E(t *testing.T) {
	pkt := sealedPacket(0xaaaa, 1, 20)[:20+8] // E2E header truncated
	if got := FlowHash(1, pkt); got == 0 {
		// The outer header is a valid IPv4 packet, so a non-zero fallback hash
		// is expected; only assert it does not panic and is deterministic.
		t.Fatal("unexpected zero hash")
	}
	if FlowHash(1, pkt) != FlowHash(1, pkt) {
		t.Fatal("hash not deterministic")
	}
}
