package dialer

// Active-side per-link P2P mTLS integration.
//
// Every active P2P carrier (SOCKS5 BIND PORT=2, Trojan BIND PORT=2, h_tunnel
// BIND PORT=2 over HTTP and WebSocket) runs the same sequence:
//
//	carrier handshake (BIND/PORT=2) → optional inner node-identity mTLS → frame transport
//
// Policy is local: identity/ present → always present the node certificate and
// verify the peer; absent → required (zero value) fails closed, optional stays
// plaintext. In optional mode a failed inner handshake is retried once over a
// fresh plaintext carrier so a new node can still reach a legacy peer during the
// mixed-version rollout.

import (
	"crypto/tls"
	"fmt"
	"net"

	"phaethon/config"
	"phaethon/frame"
	"phaethon/identity"
	"phaethon/util"
)

// errP2PIdentityRequired is returned when the local node has no identity/ but
// the link policy requires inner mTLS (the zero value).
var errP2PIdentityRequired = &p2pIdentityRequiredError{}

type p2pIdentityRequiredError struct{}

func (*p2pIdentityRequiredError) Error() string {
	return "p2p identity: local identity not deployed and p2p-identity-optional=false"
}

// peerCNCarrier is implemented by P2P frame transports that completed inner
// mTLS. The p2p package uses it to bind the certificate CN to the gossip
// hop-0 nodeID.
type peerCNCarrier interface{ PeerCN() string }

// p2pFrame carries the verified peer CN (and, for the HTTP base, the MESH-leg
// marker) alongside the frame transport. Optional carrier capabilities are
// delegated so wrapping does not change data-path behavior.
type p2pFrame struct {
	frame.FrameTransport
	cn          string
	fingerprint string
	meshLeg     bool
}

func (p *p2pFrame) PeerCN() string          { return p.cn }
func (p *p2pFrame) PeerFingerprint() string { return p.fingerprint }
func (p *p2pFrame) SupportsMeshLeg() bool   { return p.meshLeg }
func (p *p2pFrame) IsStreamCarrier() bool {
	if sc, ok := p.FrameTransport.(frame.StreamCarrier); ok {
		return sc.IsStreamCarrier()
	}
	return false
}
func (p *p2pFrame) KernelBacklogLimited() bool {
	if kb, ok := p.FrameTransport.(frame.KernelBacklogLimited); ok {
		return kb.KernelBacklogLimited()
	}
	return false
}
func (p *p2pFrame) CarrierRetransStats() (uint64, uint64, bool) {
	return frame.TransportCarrierStats(p.FrameTransport)
}
func (p *p2pFrame) SetKernelBacklogLimit(n int) bool {
	if tuner, ok := p.FrameTransport.(frame.KernelBacklogTuner); ok {
		return tuner.SetKernelBacklogLimit(n)
	}
	return false
}

func p2pIdentityOptional(p *config.Proxy) bool {
	return p != nil && p.P2PIdentityOptional
}

// secureActiveConn performs the inner mTLS client handshake when this node has
// an identity. With no identity and optional policy it returns conn unchanged.
func secureActiveConn(conn net.Conn, p *config.Proxy) (net.Conn, string, string, error) {
	id := identity.Current()
	if id == nil {
		if p2pIdentityOptional(p) {
			return conn, "", "", nil
		}
		return nil, "", "", errP2PIdentityRequired
	}
	secured, cn, err := identity.ClientHandshake(conn, id, 0)
	if err != nil {
		return nil, "", "", err
	}
	tlsConn, ok := secured.(*tls.Conn)
	if !ok {
		_ = secured.Close()
		return nil, "", "", fmt.Errorf("p2p identity: secured conn is %T, want *tls.Conn", secured)
	}
	fp, err := identity.PeerFingerprintFromConn(tlsConn)
	if err != nil {
		_ = secured.Close()
		return nil, "", "", err
	}
	return secured, cn, fp, nil
}

// dialActiveP2P runs one active carrier attempt with inner mTLS when possible.
// open(secure) dials the carrier and, when secure is true, performs the inner
// handshake. In optional mode a secure failure is retried once as plaintext so
// a new node can still reach a legacy (pre-identity) passive peer.
func dialActiveP2P(p *config.Proxy, open func(secure bool) (frame.FrameTransport, error)) (frame.FrameTransport, error) {
	id := identity.Current()
	if id == nil {
		if !p2pIdentityOptional(p) {
			return nil, errP2PIdentityRequired
		}
		return open(false)
	}
	tr, err := open(true)
	if err == nil {
		return tr, nil
	}
	if !p2pIdentityOptional(p) {
		return nil, err
	}
	name := ""
	if p != nil {
		name = p.Name
	}
	util.LogModuleWarn("dialer", "p2p inner mTLS failed, falling back to legacy plaintext (optional): proxy=%s err=%v", name, err)
	return open(false)
}

// wrapSecuredP2PFrame annotates a transport that completed inner mTLS with the
// verified peer CN. Plaintext transports (empty CN) are returned unchanged so
// their concrete shape (e.g. the HTTP MESH-leg marker) is preserved.
func wrapSecuredP2PFrame(t frame.FrameTransport, cn, fingerprint string, meshLeg bool) frame.FrameTransport {
	if cn == "" {
		return t
	}
	return &p2pFrame{FrameTransport: t, cn: cn, fingerprint: fingerprint, meshLeg: meshLeg}
}
