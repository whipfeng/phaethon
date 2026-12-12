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
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

const (
	e2eWireOverhead = 20 + 16 // E2E base header + AEAD tag (steady state)
	e2eSessionTTL   = 10 * time.Minute
	e2eRekeyEvery   = 30 * time.Minute
	e2eRetiredTTL   = 2 * time.Minute

	// First-packet queue (required mode): hold a small bounded burst per peer
	// while the handshake completes instead of dropping it.
	e2eQueueMaxPackets = 16
	e2eQueueTTL        = 2 * time.Second
)

type queuedE2EPacket struct {
	egressEIP  tcpip.Address
	inner      []byte
	maxPayload uint32
	at         time.Time
}

// Recent small packets kept for replay after a recovery handshake. The first
// packet after a peer restart (DNS query, TCP SYN) is usually small; replaying
// it under the new session avoids the one-packet cold-start loss without
// re-sending bulk data.
const (
	e2eRecentMax      = 8
	e2eRecentTTL      = 2 * time.Second
	e2eRecentMaxBytes = 512
)

type recentE2EPacket struct {
	egressEIP    tcpip.Address
	inner        []byte
	maxPayload   uint32
	sessionIndex uint32
	at           time.Time
}

// E2EEnabled reports whether the E2E data plane is active on this node.
func (m *MeshManager) E2EEnabled() bool { return m != nil && m.e2eEnabled.Load() }

// E2ERequired makes seal/open failures drop instead of falling back to IPIP.
func (m *MeshManager) E2ERequired() bool { return m != nil && m.e2eRequired.Load() }

// E2EMode reports the effective runtime mode: off | optional | required.
func (m *MeshManager) E2EMode() string {
	if !m.E2EEnabled() {
		return "off"
	}
	if m.E2ERequired() {
		return "required"
	}
	return "optional"
}

// SetE2ERequired hot-switches required↔optional on an already-enabled plane.
// Enabling or disabling the plane itself still requires a restart because the
// session manager and netstack hooks are created once at startup.
func (m *MeshManager) SetE2ERequired(required bool) {
	if m == nil || !m.E2EEnabled() {
		return
	}
	if old := m.e2eRequired.Swap(required); old != required {
		util.LogModuleInfo("e2e", "[E2E] required hot-switched %v -> %v", old, required)
	}
}

// EnableE2E wires the session manager and the netstack hooks. The caller
// resolves MeshConfig.e2e-mode at startup (off skips this call entirely).
func (m *MeshManager) EnableE2E(required bool) error {
	if m.e2eEnabled.Load() {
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
	m.e2eReasm = make(map[string]*e2e.Reassembler)
	m.e2ePlaintextSession = uint32(time.Now().UnixNano())
	if m.e2ePlaintextSession == 0 {
		m.e2ePlaintextSession = 1
	}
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
				Recover:      m.takeRecovering(peer),
				VerifyPeer: func(cn, fp string) bool {
					return m.AuthorizePeerIdentity(cn, fp)
				},
			}, nil
		},
		IdleTimeout:   10 * time.Minute,
		RekeyInterval: e2eRekeyEvery,
		RetiredTTL:    e2eRetiredTTL,
		OnError: func(peer string, err error) {
			util.LogModuleWarn("e2e", "[E2E] handshake/rekey to %s failed: %v", peer, err)
		},
	})
	m.e2eRequired.Store(required)
	m.e2eEnabled.Store(true)
	m.netstack.EnableE2E(m.sealE2E, m.openE2E)
	m.netstack.SetIPIPLegacyPolicy(m.allowLegacyIPIP)
	go m.e2eMaintenance()
	if required {
		m.prewarmE2E()
	}
	util.LogModuleInfo("e2e", "[E2E] data plane enabled (required=%v)", m.E2ERequired())
	return nil
}

// e2eMaintenance ages out sessions and rekeys long-lived ones.
func (m *MeshManager) e2eMaintenance() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-m.closeCh:
			return
		case <-ticker.C:
			if m.e2eMgr != nil {
				m.e2eMgr.Sweep()
			}
			if m.e2eStore != nil {
				m.e2eStore.Sweep(e2eSessionTTL)
			}
			m.e2eReasmMu.Lock()
			for _, r := range m.e2eReasm {
				r.Sweep()
			}
			m.e2eReasmMu.Unlock()
			m.keepalivePeers()
		}
	}
}

// allowLegacyIPIP admits plaintext IPIP only when E2E is optional. In required
// mode the handshake control flow (port 26909) is the sole exception.
func (m *MeshManager) allowLegacyIPIP(inner []byte) bool {
	if !m.E2EEnabled() || !m.E2ERequired() {
		return true
	}
	return isE2EControlPacket(inner)
}

// prewarmE2E starts background handshakes for known peers so required mode
// does not drop the first packets of every new flow.
func (m *MeshManager) prewarmE2E() {
	if m.e2eMgr == nil {
		return
	}
	rt := m.getRouteTable()
	if rt == nil {
		return
	}
	for id := range rt.nodeMap {
		if id != m.nodeID {
			m.e2eMgr.Ensure(id)
		}
	}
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
	if sess.PeerRecovered {
		m.replayRecent(sess.PeerNodeID, sess)
	}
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

// sealE2E is the netstack hook: it seals an inner packet for egress, splitting
// it into E2E-layer fragments when it exceeds maxPayload. drop=true is
// fail-closed (required mode).
func (m *MeshManager) sealE2E(egressEIP tcpip.Address, inner []byte, maxPayload uint32) ([]stack.E2ESealed, bool, bool) {
	if m.e2eMgr == nil {
		return nil, false, false
	}
	// The E2E handshake itself runs over a normal TCP connection to the peer's
	// control port. Sealing it would recursively require the session it is
	// trying to create, so control traffic cannot be sealed. If the peer
	// advertises the plaintext-bootstrap capability we still use the E2E
	// envelope (fragmentation/FlowID/DRR); otherwise legacy IPIP remains.
	if isE2EControlPacket(inner) {
		if peer := m.NodeIDForEIP(net.IP(egressEIP.AsSlice())); peer != "" &&
			m.topology.HasCapability(peer, CapabilityE2EPlaintextBootstrap) {
			return m.sealPlaintextBootstrap(inner, maxPayload)
		}
		m.e2eSealFallback.Add(1)
		return nil, false, false
	}
	peer := m.NodeIDForEIP(net.IP(egressEIP.AsSlice()))
	if peer == "" {
		// Required mode is fail-closed: an EIP that cannot be mapped to a node
		// has no session either, and plaintext IPIP would only expose the inner
		// packet to transit before the peer's required policy drops it.
		if m.E2ERequired() {
			m.e2eSealDrop.Add(1)
			util.LogModuleDebug("e2e", "[E2E] egress EIP %s has no known node, dropping (required)", egressEIP)
			return nil, false, true
		}
		m.e2eSealFallback.Add(1)
		return nil, false, false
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
			// Hold the first packets instead of dropping them while the
			// handshake completes; flushE2EQueue re-sends them afterwards.
			if m.enqueueE2E(peer, egressEIP, inner, maxPayload) {
				return nil, false, true
			}
			m.e2eSealDrop.Add(1)
			return nil, false, true
		}
		m.e2eSealFallback.Add(1)
		return nil, false, false
	}
	parts, sealed, drop := m.sealWithSession(sess, inner, maxPayload)
	if sealed && !drop {
		m.recordRecent(peer, egressEIP, inner, maxPayload, sess.SessionIndex)
	}
	return parts, sealed, drop
}

// sealWithSession seals one inner packet with an established session. It is
// shared by the packet path and the first-packet queue flush.
func (m *MeshManager) sealWithSession(sess *e2e.Session, inner []byte, maxPayload uint32) ([]stack.E2ESealed, bool, bool) {
	flowID := flowIDFromIP(inner)
	if maxPayload > 0 && uint32(len(inner)) > maxPayload {
		chunk := fragmentChunkSize(maxPayload)
		pieces, err := e2e.SplitPayload(m.e2eFragID.Add(1), inner, chunk)
		if err != nil {
			return m.sealFail(sess.PeerNodeID, err)
		}
		parts := make([]stack.E2ESealed, 0, len(pieces))
		for _, p := range pieces {
			frag := p.Frag
			sealed, err := sess.SealFragment(flowID, &frag, p.Payload)
			if err != nil {
				return m.sealFail(sess.PeerNodeID, err)
			}
			parts = append(parts, stack.E2ESealed{Payload: sealed, Proto: e2e.ProtocolNumber})
		}
		m.e2eSealed.Add(uint64(len(parts)))
		return parts, true, false
	}

	sealed, err := sess.Seal(flowID, inner)
	if err != nil {
		return m.sealFail(sess.PeerNodeID, err)
	}
	m.e2eSealed.Add(1)
	return []stack.E2ESealed{{Payload: sealed, Proto: e2e.ProtocolNumber}}, true, false
}

// sealPlaintextBootstrap builds an unsealed bootstrap frame (no AEAD) for the
// handshake control flow, reusing E2E fragmentation and FlowID. The pseudo
// session index only demultiplexes fragments on the receiver.
func (m *MeshManager) sealPlaintextBootstrap(inner []byte, maxPayload uint32) ([]stack.E2ESealed, bool, bool) {
	flowID := flowIDFromIP(inner)
	pn := m.e2ePlaintextPN.Add(1)
	header := func(frag *e2e.Fragment) e2e.Header {
		return e2e.Header{
			Version:      e2e.Version,
			SessionIndex: m.e2ePlaintextSession,
			FlowID:       flowID,
			PacketNumber: pn,
			Frag:         frag,
		}
	}
	if maxPayload > 0 && uint32(len(inner)) > maxPayload {
		chunk := fragmentChunkSize(maxPayload)
		pieces, err := e2e.SplitPayload(m.e2eFragID.Add(1), inner, chunk)
		if err != nil {
			m.e2eSealDrop.Add(1)
			util.LogModuleWarn("e2e", "[E2E] plaintext bootstrap split failed: %v", err)
			return nil, false, true
		}
		parts := make([]stack.E2ESealed, 0, len(pieces))
		for _, p := range pieces {
			frag := p.Frag
			frame, err := e2e.SealPlaintext(header(&frag), p.Payload)
			if err != nil {
				m.e2eSealDrop.Add(1)
				util.LogModuleWarn("e2e", "[E2E] plaintext bootstrap seal failed: %v", err)
				return nil, false, true
			}
			parts = append(parts, stack.E2ESealed{Payload: frame, Proto: e2e.ProtocolNumber})
		}
		m.e2ePlaintextSent.Add(uint64(len(parts)))
		return parts, true, false
	}
	frame, err := e2e.SealPlaintext(header(nil), inner)
	if err != nil {
		m.e2eSealDrop.Add(1)
		util.LogModuleWarn("e2e", "[E2E] plaintext bootstrap seal failed: %v", err)
		return nil, false, true
	}
	m.e2ePlaintextSent.Add(1)
	return []stack.E2ESealed{{Payload: frame, Proto: e2e.ProtocolNumber}}, true, false
}

func (m *MeshManager) enqueueE2E(peer string, egressEIP tcpip.Address, inner []byte, maxPayload uint32) bool {
	cp := append([]byte(nil), inner...)
	m.e2eQueueMu.Lock()
	if m.e2eQueue == nil {
		m.e2eQueue = make(map[string][]queuedE2EPacket)
	}
	if m.e2eFlushing == nil {
		m.e2eFlushing = make(map[string]bool)
	}
	if len(m.e2eQueue[peer]) >= e2eQueueMaxPackets {
		m.e2eQueueMu.Unlock()
		m.e2eQueueDropped.Add(1)
		return false
	}
	m.e2eQueue[peer] = append(m.e2eQueue[peer], queuedE2EPacket{
		egressEIP:  egressEIP,
		inner:      cp,
		maxPayload: maxPayload,
		at:         time.Now(),
	})
	start := !m.e2eFlushing[peer]
	if start {
		m.e2eFlushing[peer] = true
	}
	m.e2eQueueMu.Unlock()
	m.e2eQueued.Add(1)
	if start {
		go m.flushE2EQueue(peer)
	}
	return true
}

func (m *MeshManager) dropE2EQueue(peer string) {
	m.e2eQueueMu.Lock()
	n := len(m.e2eQueue[peer])
	delete(m.e2eQueue, peer)
	delete(m.e2eFlushing, peer)
	m.e2eQueueMu.Unlock()
	if n > 0 {
		m.e2eQueueDropped.Add(uint64(n))
	}
}

func (m *MeshManager) flushE2EQueue(peer string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sess, err := m.e2eMgr.Get(ctx, peer)
	if err != nil {
		m.dropE2EQueue(peer)
		util.LogModuleWarn("e2e", "[E2E] queued packets to %s dropped: handshake failed: %v", peer, err)
		return
	}
	for {
		m.e2eQueueMu.Lock()
		q := m.e2eQueue[peer]
		delete(m.e2eQueue, peer)
		if len(q) == 0 {
			delete(m.e2eFlushing, peer)
			m.e2eQueueMu.Unlock()
			return
		}
		m.e2eQueueMu.Unlock()
		for _, p := range q {
			if time.Since(p.at) > e2eQueueTTL {
				m.e2eQueueDropped.Add(1)
				continue
			}
			parts, sealed, drop := m.sealWithSession(sess, p.inner, p.maxPayload)
			if drop || !sealed || len(parts) == 0 || m.netstack == nil {
				m.e2eQueueDropped.Add(1)
				continue
			}
			if err := m.netstack.WriteE2EOuter(p.egressEIP, parts); err != nil {
				m.e2eQueueDropped.Add(1)
				util.LogModuleWarn("e2e", "[E2E] flush to %s failed: %v", peer, err)
			} else {
				m.e2eQueueFlushed.Add(1)
				m.recordRecent(peer, p.egressEIP, p.inner, p.maxPayload, sess.SessionIndex)
			}
		}
	}
}

func (m *MeshManager) recordRecent(peer string, egressEIP tcpip.Address, inner []byte, maxPayload uint32, sessionIndex uint32) {
	if len(inner) == 0 || len(inner) > e2eRecentMaxBytes {
		return
	}
	cp := append([]byte(nil), inner...)
	m.e2eRecentMu.Lock()
	if m.e2eRecent == nil {
		m.e2eRecent = make(map[string][]recentE2EPacket)
	}
	q := append(m.e2eRecent[peer], recentE2EPacket{
		egressEIP:    egressEIP,
		inner:        cp,
		maxPayload:   maxPayload,
		sessionIndex: sessionIndex,
		at:           time.Now(),
	})
	if len(q) > e2eRecentMax {
		q = q[len(q)-e2eRecentMax:]
	}
	m.e2eRecent[peer] = q
	m.e2eRecentMu.Unlock()
}

// replayRecent re-sends the peer's recent small packets after a recovery
// handshake. The initiator's packets were sealed with the session the peer
// lost, so they were dropped; re-sealing them under the new session closes the
// one-packet cold-start window. Only <=512B packets are kept to avoid
// duplicating bulk data on a normal restart.
func (m *MeshManager) replayRecent(peer string, sess *e2e.Session) {
	m.e2eRecentMu.Lock()
	list := m.e2eRecent[peer]
	delete(m.e2eRecent, peer)
	m.e2eRecentMu.Unlock()
	if len(list) == 0 || m.netstack == nil {
		return
	}
	for _, p := range list {
		if p.sessionIndex == sess.SessionIndex || time.Since(p.at) > e2eRecentTTL {
			continue
		}
		parts, sealed, drop := m.sealWithSession(sess, p.inner, p.maxPayload)
		if drop || !sealed || len(parts) == 0 {
			continue
		}
		if err := m.netstack.WriteE2EOuter(p.egressEIP, parts); err == nil {
			m.e2eReplayed.Add(1)
		}
	}
}

func (m *MeshManager) markRecovering(peer string) {
	m.e2eRecoverMu.Lock()
	if m.e2eRecovering == nil {
		m.e2eRecovering = make(map[string]time.Time)
	}
	m.e2eRecovering[peer] = time.Now()
	m.e2eRecoverMu.Unlock()
}

func (m *MeshManager) takeRecovering(peer string) bool {
	m.e2eRecoverMu.Lock()
	defer m.e2eRecoverMu.Unlock()
	at, ok := m.e2eRecovering[peer]
	if !ok {
		return false
	}
	delete(m.e2eRecovering, peer)
	return time.Since(at) < 10*time.Second
}

// keepalivePeers keeps established sessions warm and detects peer restarts:
// an empty sealed frame refreshes both sides' lastUsed, and a restarted peer
// answers it with the existing unknown-session recovery path.
func (m *MeshManager) keepalivePeers() {
	if m == nil || !m.E2EEnabled() || m.e2eMgr == nil || m.netstack == nil {
		return
	}
	rt := m.getRouteTable()
	if rt == nil {
		return
	}
	for id := range rt.nodeMap {
		if id == m.nodeID {
			continue
		}
		m.e2eMgr.Ensure(id)
		eip := m.GetEIPForNode(id)
		if eip == nil {
			continue
		}
		var sess *e2e.Session
		if m.e2eStore != nil {
			if s, ok := m.e2eStore.Latest(id); ok {
				sess = s
			}
		}
		if sess == nil {
			if s, ok := m.e2eMgr.Peek(id); ok {
				sess = s
			}
		}
		if sess == nil {
			continue
		}
		sealed, err := sess.Seal(0, []byte{0})
		if err != nil {
			continue
		}
		if err := m.netstack.WriteE2EOuter(tcpip.AddrFrom4Slice(eip.To4()), []stack.E2ESealed{{Payload: sealed, Proto: e2e.ProtocolNumber}}); err == nil {
			m.e2eKeepalives.Add(1)
		}
	}
}

func (m *MeshManager) keepalivePeersThrottled() {
	if m == nil || !m.E2EEnabled() {
		return
	}
	now := time.Now()
	m.e2eKeepaliveMu.Lock()
	if now.Sub(m.e2eKeepaliveLast) < 10*time.Second {
		m.e2eKeepaliveMu.Unlock()
		return
	}
	m.e2eKeepaliveLast = now
	m.e2eKeepaliveMu.Unlock()
	m.keepalivePeers()
}

func (m *MeshManager) sealFail(peer string, err error) ([]stack.E2ESealed, bool, bool) {
	if m.E2ERequired() {
		m.e2eSealDrop.Add(1)
		util.LogModuleWarn("e2e", "[E2E] seal to %s failed, dropping: %v", peer, err)
		return nil, false, true
	}
	m.e2eSealFallback.Add(1)
	return nil, false, false
}

// openE2E is the proto-253 tunnel hook: it authenticates and decrypts one
// sealed packet, reassembling E2E-layer fragments before injection.
func (m *MeshManager) openE2E(srcEIP tcpip.Address, payload []byte) ([]byte, bool) {
	if m.e2eStore == nil {
		m.e2eOpenFail.Add(1)
		return nil, false
	}
	peer := m.NodeIDForEIP(net.IP(srcEIP.AsSlice()))
	if peer == "" {
		m.e2eOpenFail.Add(1)
		return nil, false
	}
	h, consumed, err := e2e.ParseHeader(payload)
	if err != nil {
		m.e2eOpenFail.Add(1)
		return nil, false
	}
	if h.IsPlaintext() {
		return m.openPlaintextBootstrap(peer, h, payload[consumed:])
	}
	sess, ok := m.e2eStore.Lookup(peer, h.SessionIndex)
	if !ok && m.e2eMgr != nil {
		// Return traffic for a session this node initiated.
		sess, ok = m.e2eMgr.Lookup(peer, h.SessionIndex)
	}
	if !ok {
		m.e2eOpenFail.Add(1)
		m.recoverUnknownSession(peer, h.SessionIndex)
		return nil, false
	}
	_, pt, err := sess.Open(payload)
	if err != nil {
		m.e2eOpenFail.Add(1)
		return nil, false
	}
	m.e2eOpened.Add(1)
	if h.Frag != nil {
		r := m.reassemblerFor(peer)
		inner, done, err := r.Add(h, pt)
		if err != nil {
			m.e2eOpenFail.Add(1)
			return nil, false
		}
		if !done {
			return nil, true // partial fragment: consume, wait for the rest
		}
		return inner, true
	}
	return pt, true
}

// openPlaintextBootstrap accepts an unsealed bootstrap frame. Admission is
// strict: after reassembly the inner packet must be the E2E handshake TCP flow
// (ControlPort); anything else is rejected and counted.
func (m *MeshManager) openPlaintextBootstrap(peer string, h e2e.Header, payload []byte) ([]byte, bool) {
	inner := payload
	if h.Frag != nil {
		r := m.reassemblerFor(peer)
		got, done, err := r.Add(h, payload)
		if err != nil {
			m.e2ePlaintextRejected.Add(1)
			return nil, false
		}
		if !done {
			return nil, true // partial fragment: consume, wait for the rest
		}
		inner = got
	}
	if !isE2EControlPacket(inner) {
		m.e2ePlaintextRejected.Add(1)
		util.LogModuleWarn("e2e", "[E2E] plaintext bootstrap frame from %s rejected: inner is not the control flow", peer)
		return nil, false
	}
	m.e2ePlaintextOpened.Add(1)
	return inner, true
}

// e2eRehandshakeMinGap bounds recovery handshakes per peer: an unknown session
// index is also what random/spoofed sealed packets look like, and each recovery
// discards cached sessions for that peer.
const e2eRehandshakeMinGap = 10 * time.Second

// recoverUnknownSession repairs the "peer restarted, sender keeps sealing with
// the cached session" blackhole. Sessions are bidirectional, so the receiving
// side re-initiating a handshake is enough to fix both directions: the peer
// stores the new session and its seal path prefers the newest accepted session
// over the stale cached one. Our cached manager/store sessions for that peer
// are dead (its process lost the matching keys), so they are dropped first.
func (m *MeshManager) recoverUnknownSession(peer string, index uint32) {
	if m.e2eMgr == nil {
		return
	}
	now := time.Now()
	m.e2eRehandMu.Lock()
	if m.e2eRehandLast == nil {
		m.e2eRehandLast = make(map[string]time.Time)
	}
	if last, ok := m.e2eRehandLast[peer]; ok && now.Sub(last) < e2eRehandshakeMinGap {
		m.e2eRehandMu.Unlock()
		return
	}
	m.e2eRehandLast[peer] = now
	m.e2eRehandMu.Unlock()

	m.e2eRehandshake.Add(1)
	if m.e2eStore != nil {
		m.e2eStore.Drop(peer)
	}
	m.e2eMgr.Close(peer)
	util.LogModuleInfo("e2e", "[E2E] unknown session %d from %s; dropped cached sessions, re-handshaking", index, peer)
	m.markRecovering(peer)
	m.e2eMgr.Ensure(peer)
}

func (m *MeshManager) reassemblerFor(peer string) *e2e.Reassembler {
	m.e2eReasmMu.Lock()
	defer m.e2eReasmMu.Unlock()
	if m.e2eReasm == nil {
		m.e2eReasm = make(map[string]*e2e.Reassembler)
	}
	r := m.e2eReasm[peer]
	if r == nil {
		r = e2e.NewReassembler(64, 256<<10, 5*time.Second)
		m.e2eReasm[peer] = r
	}
	return r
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

// fragmentChunkSize sizes each plaintext piece so a sealed fragment (base
// header + fragment header + tag) stays within the same wire budget as a
// non-fragmented sealed packet. Without subtracting the fragment header every
// piece is 12 bytes over budget.
func fragmentChunkSize(maxPayload uint32) int {
	chunk := int(maxPayload) - e2e.FragmentHeaderLen
	if chunk < 1 {
		chunk = 1
	}
	return chunk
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
