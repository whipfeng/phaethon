package p2p

import "testing"

// The MESH leg advertises the dispatch chunk so peerWriteLoop fills one
// GET/POST body per burst instead of splitting it into 16KB pieces.
func TestMeshLegWriteBatchMaxBytes(t *testing.T) {
	mesh := newMeshLegTransport(newFakeFrameTransport(), true, true)
	defer mesh.Close()
	if got := mesh.WriteBatchMaxBytes(); got != meshLegDispatchMaxBytes {
		t.Fatalf("mesh leg WriteBatchMaxBytes = %d, want dispatch chunk %d",
			got, int64(meshLegDispatchMaxBytes))
	}
}

// The outer UDP leg wrapper must delegate so a BIND fallback still gets the
// MESH leg's larger chunk.
func TestUDPLegWriteBatchMaxBytesDelegates(t *testing.T) {
	mesh := newMeshLegTransport(newFakeFrameTransport(), true, true)
	defer mesh.Close()
	leg := newUDPLegTransport(mesh, true, "test-secret", nil, 0)
	defer leg.Close()
	if got := leg.WriteBatchMaxBytes(); got != meshLegDispatchMaxBytes {
		t.Fatalf("udp leg WriteBatchMaxBytes = %d, want delegated %d",
			got, int64(meshLegDispatchMaxBytes))
	}
}

// While data actually rides the UDP leg each frame leaves as its own datagram,
// so the batch chunk is meaningless and the safe default must win over the
// base MESH leg's larger chunk.
func TestUDPLegWriteBatchMaxBytesActiveKeepsDefault(t *testing.T) {
	mesh := newMeshLegTransport(newFakeFrameTransport(), true, true)
	defer mesh.Close()

	f := newUDPLegFSM(true, true, udpLegTimings{})
	t0 := udpLegTestBase
	f.Tick(t0)
	f.OnChannelResult(t0, true)
	f.OnGossip(t0, true, 40003)
	f.OnDataSent(t0)
	f.OnUDPInbound(t0, udpLegAddr())
	if !f.RouteDataViaUDP() {
		t.Fatal("setup: FSM not routing data via UDP")
	}

	// Struct literal avoids the transport's background loops, which would tick
	// the FSM past its active window and make the assertion flaky.
	leg := &udpLegTransport{base: mesh, fsm: f, active: true}
	if got := leg.WriteBatchMaxBytes(); got != defaultWriteBatchBytes {
		t.Fatalf("active udp leg WriteBatchMaxBytes = %d, want default %d",
			got, defaultWriteBatchBytes)
	}
}

// A carrier that advertises nothing keeps the latency-protecting default.
func TestPeerWriteBatchMaxBytesDefault(t *testing.T) {
	peer := &Peer{transport: newFakeFrameTransport()}
	if got := peer.writeBatchMaxBytes(); got != defaultWriteBatchBytes {
		t.Fatalf("default writeBatchMaxBytes = %d, want %d", got, defaultWriteBatchBytes)
	}
}
