package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"phaethon/config"
	"phaethon/dialer"
	"phaethon/frame"
	"phaethon/mesh"
	"phaethon/p2p"
)

func optionalBool(v bool) *bool { return &v }

// meshTestHandler is a p2p.MeshHandler stub capturing hello registrations and
// echoing mesh frames back to the sender.
type meshTestHandler struct {
	mu     sync.Mutex
	send   mesh.PeerSender
	nodeID string

	regCh   chan string
	meshGot chan []byte
}

func (h *meshTestHandler) HandleMeshFrame(fromNodeID string, linkNIC *mesh.LinkNIC, f []byte) {
	h.mu.Lock()
	s := h.send
	h.mu.Unlock()
	h.meshGot <- f
	if s != nil {
		_ = s.Send(f) // echo back to the client
	}
}

func (h *meshTestHandler) HandleTopologyGossip(sender mesh.PeerSender, info mesh.GossipInfo) {}

func (h *meshTestHandler) HandleGossipPull(sender mesh.PeerSender, wanted []mesh.LSADigest) {}

func (h *meshTestHandler) HandleProbe(sender mesh.PeerSender, data []byte) {}

func (h *meshTestHandler) HandleProbeReply(sender mesh.PeerSender, data []byte) {}

func (h *meshTestHandler) CreateLinkNIC(sender mesh.PeerSender, nodeID, subnet string) *mesh.LinkNIC {
	// d76ca03a 起注册以 LinkNIC 就绪为准：桩必须返回可用 NIC，否则建链失败
	// （LinkNIC unavailable）且 RegisterPeer 不会被调用。
	_, ipNet, err := net.ParseCIDR(subnet)
	if err != nil {
		return nil
	}
	return mesh.NewLinkNIC(77, sender, nodeID, ipNet)
}

func (h *meshTestHandler) DeleteLinkNIC(linkNIC *mesh.LinkNIC) {}

func (h *meshTestHandler) RegisterPeer(sender mesh.PeerSender) {
	h.mu.Lock()
	h.send = sender
	h.nodeID = sender.GetNodeID()
	h.mu.Unlock()
	h.regCh <- sender.GetNodeID()
}

func (h *meshTestHandler) UnregisterPeer(sender mesh.PeerSender) {
	h.mu.Lock()
	if h.send == sender {
		h.send = nil
	}
	h.mu.Unlock()
}

func (h *meshTestHandler) BuildGossipInfo() *mesh.GossipInfo {
	return &mesh.GossipInfo{
		ClaimedSubnets: []mesh.GossipClaimedSubnet{
			{Subnet: "100.81.0.0/16", NodeID: "srv-node", Hop: 0},
		},
	}
}

func (h *meshTestHandler) TriggerGossip() {}

// TestHTunnelP2P_E2E runs a full loopback: client P2P transport → real P2P
// session → stub mesh handler, verifying v8 gossip-based registration, mesh
// packet echo and transport teardown.
func TestHTunnelP2P_E2E(t *testing.T) {
	handler := &meshTestHandler{
		regCh:   make(chan string, 4),
		meshGot: make(chan []byte, 4),
	}
	mgr := p2p.NewP2PManager("srv-node", "test", nil)
	mgr.SetMeshHandler(handler)

	oldMgr := p2p.GlobalP2PManager
	p2p.GlobalP2PManager = mgr
	defer func() { p2p.GlobalP2PManager = oldMgr }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srv := &HTunnelServer{
		BaseServer: BaseServer{
			Mapping: &config.Mapping{Name: "ht-mesh-test", Port: port, P2PIdentityOptional: optionalBool(true)},
		},
		Password: "testpw",
	}
	httpSrv := &http.Server{Handler: srv}
	go func() { _ = httpSrv.Serve(ln) }()
	defer httpSrv.Close()

	d := &dialer.HTunnelDialer{BaseDialer: dialer.BaseDialer{Proxy: &config.Proxy{
		Name:                "test-ht",
		Type:                "h_tunnel",
		URL:                 fmt.Sprintf("http://127.0.0.1:%d/", port),
		Password:            "testpw",
		P2PIdentityOptional: optionalBool(true),
	}}}

	tr, err := d.DialP2P()
	if err != nil {
		t.Fatalf("DialP2P: %v", err)
	}
	defer tr.Close()

	// Client initial gossip (v8: first gossip frame = connection establishment).
	hello := mesh.GossipInfo{
		Cmd:             "gossip",
		ProtocolVersion: p2p.P2PProtocolVersion,
		Seq:             1,
		ClaimedSubnets: []mesh.GossipClaimedSubnet{
			{Subnet: "100.82.0.0/16", NodeID: "cli-node", Hop: 0},
		},
	}
	helloData, _ := json.Marshal(hello)
	if err := tr.Send(frame.FrameGossip, helloData, true); err != nil {
		t.Fatalf("send gossip: %v", err)
	}

	// Server session must register the client node (registration moved into first gossip, §5.3).
	select {
	case nodeID := <-handler.regCh:
		if nodeID != "cli-node" {
			t.Fatalf("registered nodeID = %q, want cli-node", nodeID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not register client gossip")
	}

	// Server's periodic gossip must arrive at the client.
	ft, payload, err := tr.Recv()
	if err != nil {
		t.Fatalf("recv server gossip: %v", err)
	}
	if ft != frame.FrameGossip {
		t.Fatalf("expected FrameGossip, got 0x%02x", ft)
	}
	var srvHello mesh.GossipInfo
	if err := json.Unmarshal(payload, &srvHello); err != nil {
		t.Fatalf("parse server gossip: %v", err)
	}
	if srvHello.Cmd != "gossip" || srvHello.ProtocolVersion != p2p.P2PProtocolVersion {
		t.Fatalf("bad server gossip: %+v", srvHello)
	}
	hop0 := false
	for _, cs := range srvHello.ClaimedSubnets {
		if cs.Hop == 0 && cs.NodeID == "srv-node" {
			hop0 = true
		}
	}
	if !hop0 {
		t.Fatalf("server gossip missing hop=0 nodeID srv-node: %+v", srvHello)
	}

	// Mesh packet round trip: client → server handler → echo → client.
	echoPayload := []byte("mesh-echo-test")
	if err := tr.Send(frame.FrameMeshPacket, echoPayload, false); err != nil {
		t.Fatalf("send mesh packet: %v", err)
	}
	select {
	case got := <-handler.meshGot:
		if !bytes.Equal(got, echoPayload) {
			t.Fatalf("mesh payload mismatch: %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not receive mesh packet")
	}

	echoDeadline := time.Now().Add(5 * time.Second)
	var echoed []byte
	for {
		if time.Now().After(echoDeadline) {
			t.Fatal("no echoed mesh packet")
		}
		ft, payload, err := tr.Recv()
		if err != nil {
			t.Fatalf("recv echo: %v", err)
		}
		if ft == frame.FrameMeshPacket {
			echoed = payload
			break
		}
		// Skip interleaved heartbeats/gossip; keep polling.
	}
	if !bytes.Equal(echoed, echoPayload) {
		t.Fatalf("echo payload mismatch: %q", echoed)
	}

	// Teardown: client DELETE must close the server channel.
	if err := tr.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}
