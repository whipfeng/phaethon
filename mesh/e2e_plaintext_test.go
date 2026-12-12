package mesh

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"

	"phaethon/e2e"

	"gvisor.dev/gvisor/pkg/tcpip"
)

func controlTCPPacket(size int, dstPort uint16) []byte {
	if size < 40 {
		size = 40
	}
	b := make([]byte, size)
	b[0] = 0x45
	binary.BigEndian.PutUint16(b[2:4], uint16(size))
	b[9] = 6 // TCP
	copy(b[12:16], []byte{198, 51, 100, 2})
	copy(b[16:20], []byte{198, 51, 100, 9})
	binary.BigEndian.PutUint16(b[20:22], 40000)
	binary.BigEndian.PutUint16(b[22:24], dstPort)
	return b
}

func newPlaintextTestManager(t *testing.T) *MeshManager {
	t.Helper()
	m := NewMeshManager("self", net.ParseIP("198.51.100.1"), nil,
		mustCIDR(t, "198.51.100.0/28"), "198.51.100.0/28", nil, nil,
		mustCIDR(t, "198.51.100.0/24"), 28)
	m.e2eMgr = new(e2e.Manager) // control branch only; no manager methods are used
	m.e2eStore = e2e.NewStore()
	m.e2ePlaintextSession = 424242
	m.topology.mu.Lock()
	if ok, _ := m.topology.upsertLSALocked(&NodeLSA{
		Type: LSATypeTopology, Origin: "peerCap", Version: 1,
		Subnet: "198.51.100.16/28",
		Caps:   []string{CapabilityE2EPlaintextBootstrap},
	}); !ok {
		m.topology.mu.Unlock()
		t.Fatal("peerCap LSA not accepted")
	}
	if ok, _ := m.topology.upsertLSALocked(&NodeLSA{
		Type: LSATypeTopology, Origin: "peerOld", Version: 1,
		Subnet: "198.51.100.32/28",
	}); !ok {
		m.topology.mu.Unlock()
		t.Fatal("peerOld LSA not accepted")
	}
	m.topology.mu.Unlock()
	m.recomputeRoutes()
	return m
}

func eipOf(t *testing.T, m *MeshManager, nodeID string) tcpip.Address {
	t.Helper()
	sn := m.topology.SubnetForNode(nodeID)
	if sn == nil {
		t.Fatalf("subnet for %s unknown", nodeID)
	}
	eip := CalculateEIP(sn)
	if eip == nil {
		t.Fatalf("EIP for %s unknown", nodeID)
	}
	return tcpip.AddrFrom4Slice(eip.To4())
}

// TestPlaintextBootstrapSelection：对端声明能力才发明文 E2E 信封，否则回退 IPIP。
func TestPlaintextBootstrapSelection(t *testing.T) {
	m := newPlaintextTestManager(t)
	inner := controlTCPPacket(60, e2e.ControlPort)

	parts, sealed, drop := m.sealE2E(eipOf(t, m, "peerCap"), inner, 1153)
	if !sealed || drop || len(parts) != 1 {
		t.Fatalf("capable peer: sealed=%v drop=%v parts=%d", sealed, drop, len(parts))
	}
	if parts[0].Proto != e2e.ProtocolNumber {
		t.Fatalf("proto=%d, want %d", parts[0].Proto, e2e.ProtocolNumber)
	}
	h, consumed, err := e2e.ParseHeader(parts[0].Payload)
	if err != nil || !h.IsPlaintext() {
		t.Fatalf("not a plaintext frame: h=%+v err=%v", h, err)
	}
	if !bytes.Equal(parts[0].Payload[consumed:], inner) {
		t.Fatal("plaintext payload mismatch")
	}

	parts, sealed, drop = m.sealE2E(eipOf(t, m, "peerOld"), inner, 1153)
	if sealed || drop || parts != nil {
		t.Fatalf("legacy peer must fall back to IPIP: sealed=%v drop=%v parts=%d", sealed, drop, len(parts))
	}
	if m.e2eSealFallback.Load() != 1 {
		t.Fatalf("fallback counter=%d, want 1", m.e2eSealFallback.Load())
	}
}

// TestPlaintextOpenAdmissionAndReassembly：接收端只放行 26909 控制流；分片可重组。
func TestPlaintextOpenAdmissionAndReassembly(t *testing.T) {
	m := newPlaintextTestManager(t)
	peerEIP := eipOf(t, m, "peerCap")

	inner := controlTCPPacket(2000, e2e.ControlPort)
	parts, sealed, drop := m.sealE2E(peerEIP, inner, 1153)
	if !sealed || drop || len(parts) < 2 {
		t.Fatalf("fragmented seal: sealed=%v drop=%v parts=%d", sealed, drop, len(parts))
	}
	var got []byte
	for i, p := range parts {
		out, ok := m.openE2E(peerEIP, p.Payload)
		if i < len(parts)-1 {
			if !ok || out != nil {
				t.Fatalf("fragment %d: ok=%v out=%d, want consumed partial", i, ok, len(out))
			}
			continue
		}
		if !ok || !bytes.Equal(out, inner) {
			t.Fatalf("reassembly failed: ok=%v len=%d want %d", ok, len(out), len(inner))
		}
		got = out
	}
	if len(got) != len(inner) {
		t.Fatal("reassembled packet missing")
	}
	if m.e2ePlaintextOpened.Load() != 1 {
		t.Fatalf("opened=%d, want 1", m.e2ePlaintextOpened.Load())
	}

	// 非 26909 的内层包必须拒绝。
	nonControl := controlTCPPacket(60, 443)
	frame, err := e2e.SealPlaintext(e2e.Header{
		Version: e2e.Version, SessionIndex: m.e2ePlaintextSession, FlowID: 1,
	}, nonControl)
	if err != nil {
		t.Fatalf("SealPlaintext: %v", err)
	}
	if _, ok := m.openE2E(peerEIP, frame); ok {
		t.Fatal("non-control plaintext frame must be rejected")
	}
	if m.e2ePlaintextRejected.Load() != 1 {
		t.Fatalf("rejected=%d, want 1", m.e2ePlaintextRejected.Load())
	}
}

// TestOwnLSACarriesPlaintextCapability：本节点通告能力，拓扑可查询。
func TestOwnLSACarriesPlaintextCapability(t *testing.T) {
	m := newPlaintextTestManager(t)
	own := m.buildOwnLSA(nil, nil, nil)
	if len(own.Caps) != 1 || own.Caps[0] != CapabilityE2EPlaintextBootstrap {
		t.Fatalf("own caps=%v", own.Caps)
	}
	if !m.topology.HasCapability("peerCap", CapabilityE2EPlaintextBootstrap) {
		t.Fatal("peerCap capability not stored")
	}
	if m.topology.HasCapability("peerOld", CapabilityE2EPlaintextBootstrap) {
		t.Fatal("peerOld must not advertise the capability")
	}
}
