package mesh

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strconv"
	"time"

	"phaethon/e2e"
	"phaethon/identity"
	"phaethon/util"

	"gvisor.dev/gvisor/pkg/tcpip"
)

const (
	e2eWireOverhead = 20 + 16 // E2E base header + AEAD tag (steady state)
)

// E2EEnabled reports whether the E2E data plane is active on this node.
func (m *MeshManager) E2EEnabled() bool { return m != nil && m.e2eEnabled }

// E2ERequired makes seal/open failures drop instead of falling back to IPIP.
func (m *MeshManager) E2ERequired() bool { return m.e2eRequired }

// EnableE2E wires the session manager and the netstack hooks. The caller
// decides whether to invoke it (env or deploy-dir marker).
func (m *MeshManager) EnableE2E(required bool) error {
	if m.e2eEnabled {
		return nil
	}
	id := identity.Current()
	if id == nil {
		return fmt.Errorf("e2e: identity/ not deployed")
	}
	if m.netstack == nil {
		return fmt.Errorf("e2e: netstack not bound")
	}
	m.e2eStore = e2e.NewStore()
	m.e2eMgr = e2e.NewManager(e2e.ManagerConfig{
		Dial: m.dialE2E,
		ConfigForPeer: func(peer string) (e2e.HandshakeConfig, error) {
			cur := identity.Current()
			if cur == nil {
				return e2e.HandshakeConfig{}, fmt.Errorf("e2e: identity/ not deployed")
			}
			return e2e.HandshakeConfig{
				Certificate:  cur.Certificate,
				RootCAs:      cur.CACertPool,
				ExpectedPeer: peer,
				VerifyPeer: func(cn, fp string) bool {
					return m.AuthorizePeerIdentity(cn, fp)
				},
			}, nil
		},
		IdleTimeout: 10 * time.Minute,
	})
	m.e2eEnabled = true
	m.e2eRequired = required
	m.netstack.EnableE2E(m.sealE2E, m.openE2E)
	util.LogModuleInfo("e2e", "[E2E] data plane enabled (required=%v)", m.E2ERequired())
	return nil
}

// ServeE2EConn accepts one E2E handshake connection from the built-in TCP
// handler (mesh-internal control port). Data never flows over this connection.
func (m *MeshManager) ServeE2EConn(conn net.Conn, srcAddr string, srcPort int, dstAddr string, dstPort int) {
	id := identity.Current()
	if id == nil || m.e2eStore == nil {
		_ = conn.Close()
		return
	}
	cfg := e2e.HandshakeConfig{
		Certificate: id.Certificate,
		RootCAs:     id.CACertPool,
		VerifyPeer: func(cn, fp string) bool {
			return m.AuthorizePeerIdentity(cn, fp)
		},
	}
	sess, err := e2e.Accept(conn, cfg)
	if err != nil {
		util.LogModuleWarn("e2e", "[E2E] handshake from %s rejected: %v", srcAddr, err)
		_ = conn.Close()
		return
	}
	m.e2eStore.Put(sess)
	_ = conn.Close()
	util.LogModuleInfo("e2e", "[E2E] session accepted peer=%s index=%d", sess.PeerNodeID, sess.SessionIndex)
}

func (m *MeshManager) dialE2E(ctx context.Context, peer string) (net.Conn, error) {
	subnet := m.subnetForNode(peer)
	if subnet == nil {
		return nil, fmt.Errorf("e2e: subnet for %s unknown", peer)
	}
	// Dial the console address (subnet+9), not the EIP: the TCP handler only
	// dispatches local services for VIP/console/local-subnet addresses, and the
	// EIP is a tunnel identity that is not treated as a local service address.
	console := ConsoleAddrForSubnet(subnet)
	if console == "" {
		return nil, fmt.Errorf("e2e: console address for %s unknown", peer)
	}
	addr := net.JoinHostPort(console, strconv.Itoa(e2e.ControlPort))
	type res struct {
		conn net.Conn
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		c, err := m.netstack.NetDial("tcp", addr)
		ch <- res{conn: c, err: err}
	}()
	select {
	case r := <-ch:
		return r.conn, r.err
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.conn != nil {
				_ = r.conn.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// sealE2E is the netstack hook: it seals an inner packet for egress and picks
// the outer protocol. drop=true is fail-closed (required mode).
func (m *MeshManager) sealE2E(egressEIP tcpip.Address, inner []byte) ([]byte, uint8, bool, bool) {
	if m.e2eMgr == nil {
		return nil, 0, false, false
	}
	// The E2E handshake itself runs over a normal TCP connection to the peer's
	// control port. Sealing it would recursively require the session it is
	// trying to create, so control traffic deliberately falls back to IPIP.
	if isE2EControlPacket(inner) {
		m.e2eSealFallback.Add(1)
		return nil, 0, false, false
	}
	peer := m.NodeIDForEIP(net.IP(egressEIP.AsSlice()))
	if peer == "" {
		m.e2eSealFallback.Add(1)
		return nil, 0, false, false
	}
	// Prefer the session the peer initiated: it is bidirectional and needs no
	// second handshake for return traffic. Otherwise use a cached client-side
	// session; never block the packet path on a handshake.
	var sess *e2e.Session
	if m.e2eStore != nil {
		if s, ok := m.e2eStore.Latest(peer); ok {
			sess = s
		}
	}
	if sess == nil {
		if s, ok := m.e2eMgr.Peek(peer); ok {
			sess = s
		}
	}
	if sess == nil {
		m.e2eMgr.Ensure(peer)
		if m.E2ERequired() {
			m.e2eSealDrop.Add(1)
			return nil, 0, false, true
		}
		m.e2eSealFallback.Add(1)
		return nil, 0, false, false
	}
	sealed, err := sess.Seal(flowIDFromIP(inner), inner)
	if err != nil {
		if m.E2ERequired() {
			m.e2eSealDrop.Add(1)
			util.LogModuleWarn("e2e", "[E2E] seal to %s failed, dropping: %v", peer, err)
			return nil, 0, false, true
		}
		m.e2eSealFallback.Add(1)
		return nil, 0, false, false
	}
	m.e2eSealed.Add(1)
	return sealed, e2e.ProtocolNumber, true, false
}

// openE2E is the proto-253 tunnel hook: it authenticates and decrypts one
// sealed packet from the ingress node.
func (m *MeshManager) openE2E(srcEIP tcpip.Address, payload []byte) ([]byte, bool) {
	if m.e2eStore == nil {
		return nil, false
	}
	peer := m.NodeIDForEIP(net.IP(srcEIP.AsSlice()))
	if peer == "" {
		return nil, false
	}
	h, _, err := e2e.ParseHeader(payload)
	if err != nil {
		return nil, false
	}
	sess, ok := m.e2eStore.Lookup(peer, h.SessionIndex)
	if !ok && m.e2eMgr != nil {
		// Return traffic for a session this node initiated.
		sess, ok = m.e2eMgr.Lookup(peer, h.SessionIndex)
	}
	if !ok {
		m.e2eOpenFail.Add(1)
		return nil, false
	}
	_, inner, err := sess.Open(payload)
	if err != nil {
		m.e2eOpenFail.Add(1)
		return nil, false
	}
	m.e2eOpened.Add(1)
	return inner, true
}

// NodeIDForEIP maps a node's EIP to its nodeID (local node included).
func (m *MeshManager) NodeIDForEIP(ip net.IP) string {
	ip4 := ip.To4()
	if ip4 == nil {
		return ""
	}
	if m.subnet != nil {
		if e := CalculateEIP(m.subnet); e != nil && e.Equal(ip4) {
			return m.nodeID
		}
	}
	rt := m.getRouteTable()
	if rt == nil {
		return ""
	}
	for id, info := range rt.nodeMap {
		if info == nil || info.subnet == nil {
			continue
		}
		if e := CalculateEIP(info.subnet); e != nil && e.Equal(ip4) {
			return id
		}
	}
	return ""
}

// e2eInnerBudget reduces the inner packet budget by the E2E header/tag overhead.
func e2eInnerBudget(pathMTU uint16) uint32 {
	b := InnerBudgetForPath(pathMTU)
	if b > e2eWireOverhead {
		return b - e2eWireOverhead
	}
	return b
}

// isE2EControlPacket reports whether the inner packet is a TCP segment to the
// mesh-internal E2E handshake port.
func isE2EControlPacket(pkt []byte) bool {
	if len(pkt) < 20 || pkt[0]>>4 != 4 || pkt[9] != 6 {
		return false
	}
	ihl := int(pkt[0]&0x0f) * 4
	if ihl < 20 || len(pkt) < ihl+4 {
		return false
	}
	src := binary.BigEndian.Uint16(pkt[ihl : ihl+2])
	dst := binary.BigEndian.Uint16(pkt[ihl+2 : ihl+4])
	// Both directions of the handshake TCP flow must stay on legacy IPIP:
	// the SYN has dst=ControlPort, the SYN-ACK/ACKs have src=ControlPort.
	return src == e2e.ControlPort || dst == e2e.ControlPort
}

func flowIDFromIP(pkt []byte) uint32 {
	if len(pkt) < 20 || pkt[0]>>4 != 4 {
		return 0
	}
	ihl := int(pkt[0]&0x0f) * 4
	if ihl < 20 || len(pkt) < ihl {
		return 0
	}
	proto := pkt[9]
	src := net.IP(pkt[12:16])
	dst := net.IP(pkt[16:20])
	var sp, dp uint16
	switch proto {
	case 6, 17:
		if len(pkt) >= ihl+4 {
			sp = binary.BigEndian.Uint16(pkt[ihl : ihl+2])
			dp = binary.BigEndian.Uint16(pkt[ihl+2 : ihl+4])
		}
	}
	return e2e.FlowIDForTuple(proto, src, dst, sp, dp)
}
