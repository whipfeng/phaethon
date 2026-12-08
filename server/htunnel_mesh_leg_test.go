package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"phaethon/config"
	"phaethon/dialer"
	"phaethon/frame"
	"phaethon/mesh"
	"phaethon/p2p"
)

// TestHTunnelMeshLegXL_E2E exercises the X-L data leg over a live P2P
// session: no HEAD, no channel id — the client addresses the passive peer by
// its gossip Seq and POST/GET frames directly.
func TestHTunnelMeshLegXL_E2E(t *testing.T) {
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
			Mapping: &config.Mapping{Name: "ht-meshleg-test", Port: port, P2PIdentityOptional: optionalBool(true)},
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

	select {
	case <-handler.regCh:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not register client gossip")
	}

	// Learn the passive link's Seq from the server's own gossip; X-L uses it.
	var srvSeq uint16
	deadline := time.Now().Add(5 * time.Second)
	for srvSeq == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no server gossip")
		}
		ft, payload, err := tr.Recv()
		if err != nil {
			t.Fatalf("recv server gossip: %v", err)
		}
		if ft != frame.FrameGossip {
			continue
		}
		var g mesh.GossipInfo
		if err := json.Unmarshal(payload, &g); err == nil {
			srvSeq = g.Seq
		}
	}
	if srvSeq == 0 {
		t.Fatal("server gossip carried no Seq")
	}

	var writeSeq uint64
	leg, err := d.DialP2PMeshLeg(srvSeq, 1, func() uint64 {
		writeSeq++
		return writeSeq
	})
	if err != nil {
		t.Fatalf("DialP2PMeshLeg: %v", err)
	}
	defer leg.Close()

	payload := []byte("mesh-leg-xl-payload")
	if err := leg.Send(frame.FrameMeshPacket, payload, false); err != nil {
		t.Fatalf("leg send: %v", err)
	}

	select {
	case got := <-handler.meshGot:
		if !bytes.Equal(got, payload) {
			t.Fatalf("mesh payload mismatch: %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not receive frame over X-L leg")
	}

	// The echo posted by the handler must come back through the same leg.
	type recvOut struct {
		ft  byte
		got []byte
		err error
	}
	echoCh := make(chan recvOut, 1)
	go func() {
		ft, got, err := leg.Recv()
		echoCh <- recvOut{ft: ft, got: got, err: err}
	}()
	select {
	case r := <-echoCh:
		if r.err != nil {
			t.Fatalf("leg recv echo: %v", r.err)
		}
		if r.ft != frame.FrameMeshPacket || !bytes.Equal(r.got, payload) {
			t.Fatalf("unexpected echo: type=0x%02x payload=%q", r.ft, r.got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no echo over X-L leg")
	}
}
