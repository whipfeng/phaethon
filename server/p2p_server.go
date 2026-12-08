package server

import (
	"crypto/tls"
	"net"

	"phaethon/frame"
	"phaethon/identity"
	"phaethon/p2p"
	"phaethon/util"
)

// handleP2PConnection handles an incoming P2P byte-stream connection (PORT=2).
// LegSecret is the accepting proxy's own credential; it keys the link's UDP leg
// and must match the dialer's contract on the active side.
//
// The passive identity policy is enforced here, before the P2P session starts:
// a TLS handshake record triggers full mutual node-identity TLS (the peer must
// present a certificate signed by the mesh CA with a valid non-wildcard CN); a
// legacy plaintext stream is accepted only when the mapping is
// p2p-identity-optional. A required mapping with no local identity fails closed.
func handleP2PConnection(conn net.Conn, address, legSecret string, meshCapable, identityOptional bool) {
	secured, peerCN, err := identity.ServerAccept(conn, identityOptional, 0)
	if err != nil {
		util.LogModuleWarn("p2p", "[P2P] incoming connection from %s rejected: %v", address, err)
		conn.Close()
		return
	}
	var peerFingerprint string
	if peerCN != "" {
		if tlsConn, ok := secured.(*tls.Conn); ok {
			peerFingerprint, _ = identity.PeerFingerprintFromConn(tlsConn)
		}
	}
	p2p.HandleP2PConnection(secured, address, legSecret, meshCapable, peerCN, peerFingerprint)
}

// handleP2PTransport runs a P2P session over an established frame transport
// (htunnel mesh channel path — no reverse server splice). peerCN/peerFingerprint
// are the verified inner-mTLS identity (empty for a legacy plaintext session).
func handleP2PTransport(t frame.FrameTransport, address, legSecret string, meshCapable bool, peerCN, peerFingerprint string) {
	p2p.HandleP2PTransport(t, address, legSecret, meshCapable, peerCN, peerFingerprint)
}
