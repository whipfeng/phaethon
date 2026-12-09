package mesh

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"testing"

	"phaethon/e2e"
)

func tcpPacket(dstPort uint16, proto byte) []byte {
	b := make([]byte, 20+20)
	b[0] = 0x45
	binary.BigEndian.PutUint16(b[2:4], uint16(len(b)))
	b[9] = proto
	copy(b[12:16], []byte{100, 3, 0, 2})
	copy(b[16:20], []byte{100, 2, 0, 3})
	if proto == 6 || proto == 17 {
		binary.BigEndian.PutUint16(b[20:22], 40000)
		binary.BigEndian.PutUint16(b[22:24], dstPort)
	}
	return b
}

func TestIsE2EControlPacket(t *testing.T) {
	if !isE2EControlPacket(tcpPacket(e2e.ControlPort, 6)) {
		t.Fatal("control port not detected")
	}
	if isE2EControlPacket(tcpPacket(443, 6)) {
		t.Fatal("port 443 misdetected as control")
	}
	if isE2EControlPacket(tcpPacket(e2e.ControlPort, 17)) {
		t.Fatal("udp must not be treated as the TCP control channel")
	}
	reverse := tcpPacket(40000, 6)
	binary.BigEndian.PutUint16(reverse[20:22], e2e.ControlPort)
	if !isE2EControlPacket(reverse) {
		t.Fatal("reverse control flow (src port) not detected")
	}
	if isE2EControlPacket([]byte{0x45}) {
		t.Fatal("short packet misdetected")
	}
}

func TestE2EInnerBudget(t *testing.T) {
	if got, want := e2eInnerBudget(1280), InnerBudgetForPath(1280)-e2eWireOverhead; got != want {
		t.Fatalf("budget=%d want %d", got, want)
	}
	if got, want := e2eInnerBudget(0), uint32(InnerMTU-e2eWireOverhead); got != want {
		t.Fatalf("undeclared budget=%d want %d", got, want)
	}
}

func TestFlowIDFromIP(t *testing.T) {
	a := flowIDFromIP(tcpPacket(443, 6))
	b := flowIDFromIP(tcpPacket(443, 6))
	if a == 0 || a != b {
		t.Fatalf("flow id unstable: %x %x", a, b)
	}
	if a == flowIDFromIP(tcpPacket(80, 6)) {
		t.Fatal("port not reflected in flow id")
	}
	if a == flowIDFromIP(tcpPacket(443, 17)) {
		t.Fatal("protocol not reflected in flow id")
	}
	if flowIDFromIP([]byte{0x45}) != 0 {
		t.Fatal("short packet must yield 0")
	}
}

// An unknown session index means the peer restarted and lost its keys. The
// receiver drops its dead cached sessions for that peer and re-initiates the
// handshake (bidirectional sessions make one side's handshake repair both
// directions). Spoofed indexes must not cause unbounded handshake churn.
func TestRecoverUnknownSessionDropsAndThrottles(t *testing.T) {
	m := &MeshManager{}
	m.e2eStore = e2e.NewStore()
	m.e2eStore.Put(&e2e.Session{PeerNodeID: "peerX", SessionIndex: 1})
	m.e2eMgr = e2e.NewManager(e2e.ManagerConfig{
		Dial: func(context.Context, string) (net.Conn, error) {
			return nil, errors.New("no dial in test")
		},
	})

	m.recoverUnknownSession("peerX", 42)
	if _, ok := m.e2eStore.Latest("peerX"); ok {
		t.Fatal("cached store sessions not dropped")
	}
	if got := m.e2eRehandshake.Load(); got != 1 {
		t.Fatalf("rehandshake counter = %d, want 1", got)
	}

	m.recoverUnknownSession("peerX", 43)
	if got := m.e2eRehandshake.Load(); got != 1 {
		t.Fatalf("throttle failed: counter = %d, want 1", got)
	}
}
