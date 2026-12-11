package mesh

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"

	"phaethon/e2e"

	"gvisor.dev/gvisor/pkg/tcpip"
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

// TestE2EFragmentChunkFitsBudget：分片路径每片密封后必须与“非分片密封包”占用
// 同一预算（base header + tag），不能因为多出 12B 分片头而超 MTU。
func TestE2EFragmentChunkFitsBudget(t *testing.T) {
	for _, mtu := range []uint16{1280, 1500, 0} {
		budget := e2eInnerBudget(mtu)
		chunk := fragmentChunkSize(budget)
		sealedPiece := chunk + e2eWireOverhead + e2e.FragmentHeaderLen
		if sealedPiece != int(budget)+e2eWireOverhead {
			t.Fatalf("mtu=%d chunk=%d sealed=%d, want %d", mtu, chunk, sealedPiece, int(budget)+e2eWireOverhead)
		}
		if mtu == 1280 {
			if total := sealedPiece + legWireOverhead; total != 1280 {
				t.Fatalf("mtu=1280 sealed piece + leg overhead = %d, want 1280", total)
			}
		}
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

// Required mode must not fall back to plaintext IPIP when the egress EIP cannot
// be mapped to a node: the peer's required policy would drop the packet anyway,
// so the fallback only leaks the inner packet to transit. Optional mode keeps
// the legacy fallback for rolling upgrades, and the control handshake always
// uses the plaintext bootstrap path (it is what creates the session).
func TestSealE2EUnknownPeerFailClosed(t *testing.T) {
	newManager := func(required bool) *MeshManager {
		m := &MeshManager{}
		m.e2eEnabled.Store(true)
		m.e2eRequired.Store(required)
		m.e2eMgr = e2e.NewManager(e2e.ManagerConfig{
			Dial: func(context.Context, string) (net.Conn, error) {
				return nil, errors.New("no dial in test")
			},
		})
		return m
	}
	eip := tcpip.AddrFrom4Slice(net.IPv4(100, 79, 0, 4).To4())

	required := newManager(true)
	parts, sealed, drop := required.sealE2E(eip, tcpPacket(443, 6), 0)
	if !drop || sealed || parts != nil {
		t.Fatalf("required unknown peer: parts=%v sealed=%v drop=%v, want drop", parts, sealed, drop)
	}
	if got := required.e2eSealDrop.Load(); got != 1 {
		t.Fatalf("drop counter=%d want 1", got)
	}
	if got := required.e2eSealFallback.Load(); got != 0 {
		t.Fatalf("fallback counter=%d want 0", got)
	}

	_, sealed, drop = required.sealE2E(eip, tcpPacket(e2e.ControlPort, 6), 0)
	if drop || sealed {
		t.Fatalf("control packet: sealed=%v drop=%v, want plaintext bootstrap", sealed, drop)
	}
	if got := required.e2eSealFallback.Load(); got != 1 {
		t.Fatalf("control fallback counter=%d want 1", got)
	}

	optional := newManager(false)
	_, sealed, drop = optional.sealE2E(eip, tcpPacket(443, 6), 0)
	if drop || sealed {
		t.Fatalf("optional unknown peer: sealed=%v drop=%v, want legacy fallback", sealed, drop)
	}
	if got := optional.e2eSealFallback.Load(); got != 1 {
		t.Fatalf("optional fallback counter=%d want 1", got)
	}
}

func TestSetE2ERequiredHotSwap(t *testing.T) {
	off := &MeshManager{}
	if off.E2EMode() != "off" {
		t.Fatalf("disabled mode=%q want off", off.E2EMode())
	}

	m := &MeshManager{}
	m.e2eEnabled.Store(true)
	m.e2eRequired.Store(true)
	if !m.E2ERequired() || m.E2EMode() != "required" {
		t.Fatalf("initial mode=%q required=%v", m.E2EMode(), m.E2ERequired())
	}
	m.SetE2ERequired(false)
	if m.E2ERequired() || m.E2EMode() != "optional" {
		t.Fatalf("after swap mode=%q required=%v", m.E2EMode(), m.E2ERequired())
	}
	m.SetE2ERequired(false)
	if m.E2EMode() != "optional" {
		t.Fatalf("idempotent swap mode=%q", m.E2EMode())
	}
}

// Required mode queues the first packets per peer while the handshake runs
// instead of dropping them. The flush goroutine re-sends them once the session
// is ready; a failed handshake drops the queue and is counted separately.
func TestSealE2EQueuesWithoutSession(t *testing.T) {
	block := make(chan struct{})
	m := &MeshManager{}
	m.e2eEnabled.Store(true)
	m.e2eRequired.Store(true)
	m.e2eMgr = e2e.NewManager(e2e.ManagerConfig{
		Dial: func(context.Context, string) (net.Conn, error) {
			<-block
			return nil, errors.New("test dial")
		},
	})
	peerSubnet := &net.IPNet{IP: net.IPv4(100, 79, 0, 0).To4(), Mask: net.CIDRMask(16, 32)}
	m.routeTable.Store(&routeTable{nodeMap: map[string]*nodeInfo{"peerX": {subnet: peerSubnet}}})
	eip := tcpip.AddrFrom4Slice(net.IPv4(100, 79, 0, 4).To4())

	parts, sealed, drop := m.sealE2E(eip, tcpPacket(443, 6), 0)
	if !drop || sealed || parts != nil {
		t.Fatalf("no-session required: parts=%v sealed=%v drop=%v, want queued/drop", parts, sealed, drop)
	}
	if got := m.e2eQueued.Load(); got != 1 {
		t.Fatalf("queued counter=%d want 1", got)
	}
	if got := m.e2eSealDrop.Load(); got != 0 {
		t.Fatalf("queued packet counted as drop: %d", got)
	}
	m.e2eQueueMu.Lock()
	queued := len(m.e2eQueue["peerX"])
	m.e2eQueueMu.Unlock()
	if queued != 1 {
		t.Fatalf("queue len=%d want 1", queued)
	}

	close(block)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && m.e2eQueueDropped.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := m.e2eQueueDropped.Load(); got != 1 {
		t.Fatalf("queue dropped counter=%d want 1", got)
	}
}

func TestRecoverFlagOneShot(t *testing.T) {
	m := &MeshManager{}
	m.markRecovering("peerX")
	if !m.takeRecovering("peerX") {
		t.Fatal("first take must see the recovery flag")
	}
	if m.takeRecovering("peerX") {
		t.Fatal("recovery flag must be consumed once")
	}
}

func TestRecordRecentBounds(t *testing.T) {
	m := &MeshManager{}
	eip := tcpip.AddrFrom4Slice(net.IPv4(100, 79, 0, 4).To4())
	small := make([]byte, 60)
	for i := 0; i < e2eRecentMax+4; i++ {
		m.recordRecent("peerX", eip, small, 0, 1)
	}
	m.e2eRecentMu.Lock()
	n := len(m.e2eRecent["peerX"])
	m.e2eRecentMu.Unlock()
	if n != e2eRecentMax {
		t.Fatalf("recent ring len=%d want %d", n, e2eRecentMax)
	}

	m.recordRecent("peerX", eip, make([]byte, e2eRecentMaxBytes+1), 0, 1)
	m.e2eRecentMu.Lock()
	n = len(m.e2eRecent["peerX"])
	m.e2eRecentMu.Unlock()
	if n != e2eRecentMax {
		t.Fatalf("oversize packet must not enter the ring: len=%d", n)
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
