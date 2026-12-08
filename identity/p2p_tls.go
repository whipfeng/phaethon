package identity

// Per-link P2P mutual TLS (inner identity layer).
//
// The carrier protocol (SOCKS5/Trojan/h_tunnel BIND PORT=2) authenticates the
// link's shared credential and may already provide transport encryption (the
// outer Trojan TLS, h_tunnel XChaCha20 body crypto, WebSocket). This layer adds
// what the shared credential cannot: proof of *which* node is on the other end.
// Both sides present the node certificate from identity/ and verify the peer
// chain against the mesh CA, rejecting the wildcard CN and any non-nodeID CN.
//
// Wire placement: after the carrier handshake and before frame transport. The
// first bytes on the session stream are a TLS handshake record (0x16 0x03),
// which the passive side detects. The legacy plaintext frame stream also starts
// with 0x16 when the first frame is StripeAttach, so detection requires the TLS
// version byte as well: a StripeAttach header's second byte is the length high
// byte (0x00 for its small payload), never 0x03.

import (
	"bufio"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"time"
)

const (
	// AllNodeID is the wildcard identity reserved for operator tooling. It never
	// authenticates a node-to-node link (design §11).
	AllNodeID = "all"

	// DefaultP2PHandshakeTimeout bounds the inner TLS handshake and the passive
	// plaintext sniff. It matches the frame transport's 60s read deadline scale
	// while failing a dead/stalled handshake sooner.
	DefaultP2PHandshakeTimeout = 30 * time.Second
)

var (
	// ErrP2PNoIdentity is returned when this node has no identity/ deployed but
	// the requested policy requires (or a peer initiated) inner mTLS.
	ErrP2PNoIdentity = errors.New("p2p identity: local identity not deployed")
	// ErrP2PPlaintextRejected is returned when a required passive policy sees a
	// legacy plaintext session.
	ErrP2PPlaintextRejected = errors.New("p2p identity: plaintext session rejected (required)")
	// ErrP2PPeerCN is returned when a peer certificate CN is missing, malformed
	// or the reserved wildcard.
	ErrP2PPeerCN = errors.New("p2p identity: invalid peer certificate CN")
)

// ValidPeerCN validates a peer certificate common name as a node identity.
func ValidPeerCN(cn string) error {
	if cn == "" {
		return fmt.Errorf("%w: empty", ErrP2PPeerCN)
	}
	if cn == AllNodeID {
		return fmt.Errorf("%w: reserved CN %q", ErrP2PPeerCN, cn)
	}
	if !nodeIDPattern.MatchString(cn) {
		return fmt.Errorf("%w: %q is not a valid nodeID", ErrP2PPeerCN, cn)
	}
	return nil
}

// NewP2PClientConfig builds the active side's inner P2P mTLS client config. The
// local node certificate is presented; the server chain is verified against the
// local CA and its CN must be a valid nodeID. Node certs are named by CN, not
// DNS SANs, so hostname verification is replaced by VerifyConnection.
func NewP2PClientConfig(id *Identity) *tls.Config {
	if id == nil {
		return nil
	}
	return &tls.Config{
		Certificates:       []tls.Certificate{id.Certificate},
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, // replaced by VerifyConnection below
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyP2PPeerChain(cs, id.CACertPool)
		},
	}
}

// NewP2PServerConfig builds the passive side's inner P2P mTLS server config. It
// always requires a valid client certificate: callers only build it after a TLS
// record was detected, so a TLS-initiating peer never gets an anonymous
// handshake even when the mapping policy is optional.
func NewP2PServerConfig(id *Identity) *tls.Config {
	if id == nil {
		return nil
	}
	return &tls.Config{
		Certificates: []tls.Certificate{id.Certificate},
		MinVersion:   tls.VersionTLS12,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    id.CACertPool,
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyP2PPeerChain(cs, id.CACertPool)
		},
	}
}

// verifyP2PPeerChain validates the peer leaf CN and its chain against roots.
// Intermediates carried by the peer are honored.
func verifyP2PPeerChain(cs tls.ConnectionState, roots *x509.CertPool) error {
	if len(cs.PeerCertificates) == 0 {
		return fmt.Errorf("%w: peer sent no certificate", ErrP2PPeerCN)
	}
	leaf := cs.PeerCertificates[0]
	if err := ValidPeerCN(leaf.Subject.CommonName); err != nil {
		return err
	}
	intermediates := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		intermediates.AddCert(c)
	}
	opts := x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}
	if _, err := leaf.Verify(opts); err != nil {
		return fmt.Errorf("%w: chain not trusted: %v", ErrP2PPeerCN, err)
	}
	return nil
}

// PeerCNFromState returns the validated CN of the peer's leaf certificate.
func PeerCNFromState(cs tls.ConnectionState) (string, error) {
	if len(cs.PeerCertificates) == 0 {
		return "", fmt.Errorf("%w: peer sent no certificate", ErrP2PPeerCN)
	}
	cn := cs.PeerCertificates[0].Subject.CommonName
	if err := ValidPeerCN(cn); err != nil {
		return "", err
	}
	return cn, nil
}

// PeerCNFromConn returns the validated peer CN from a completed TLS handshake.
func PeerCNFromConn(c *tls.Conn) (string, error) {
	if c == nil {
		return "", fmt.Errorf("%w: nil connection", ErrP2PPeerCN)
	}
	return PeerCNFromState(c.ConnectionState())
}

// PeerFingerprintFromConn returns the SHA-256 fingerprint of the verified leaf,
// matching the fingerprint format used by the CA roster.
func PeerFingerprintFromConn(c *tls.Conn) (string, error) {
	if c == nil {
		return "", fmt.Errorf("%w: nil connection", ErrP2PPeerCN)
	}
	cs := c.ConnectionState()
	if len(cs.PeerCertificates) == 0 {
		return "", fmt.Errorf("%w: peer sent no certificate", ErrP2PPeerCN)
	}
	return fmt.Sprintf("%x", sha256.Sum256(cs.PeerCertificates[0].Raw)), nil
}

// IsTLSRecordPrefix reports whether b starts a TLS handshake record. It matches
// {0x16, 0x03}. The frame protocol reuses 0x16 for StripeAttach; that frame's
// second byte is the length high byte (0x00 for the small attach payload), so
// it never collides with a TLS record version (0x03).
func IsTLSRecordPrefix(b []byte) bool {
	return len(b) >= 2 && b[0] == 0x16 && b[1] == 0x03
}

// ClientHandshake runs the inner P2P mTLS client handshake over conn and
// returns the TLS connection plus the verified peer CN.
func ClientHandshake(conn net.Conn, id *Identity, timeout time.Duration) (net.Conn, string, error) {
	if id == nil {
		return nil, "", ErrP2PNoIdentity
	}
	if timeout <= 0 {
		timeout = DefaultP2PHandshakeTimeout
	}
	tlsConn := tls.Client(conn, NewP2PClientConfig(id))
	_ = conn.SetDeadline(time.Now().Add(timeout))
	stop := closeOnTimeout(conn, timeout)
	err := tlsConn.Handshake()
	stop()
	_ = conn.SetDeadline(time.Time{})
	if err != nil {
		return nil, "", fmt.Errorf("p2p client mTLS: %w", err)
	}
	cn, err := PeerCNFromConn(tlsConn)
	if err != nil {
		_ = tlsConn.Close()
		return nil, "", err
	}
	return tlsConn, cn, nil
}

// ServerHandshake runs the inner P2P mTLS server handshake over conn. The
// caller has already decided the peer speaks TLS (detected record).
func ServerHandshake(conn net.Conn, id *Identity, timeout time.Duration) (net.Conn, string, error) {
	if id == nil {
		return nil, "", ErrP2PNoIdentity
	}
	if timeout <= 0 {
		timeout = DefaultP2PHandshakeTimeout
	}
	tlsConn := tls.Server(conn, NewP2PServerConfig(id))
	_ = conn.SetDeadline(time.Now().Add(timeout))
	stop := closeOnTimeout(conn, timeout)
	err := tlsConn.Handshake()
	stop()
	_ = conn.SetDeadline(time.Time{})
	if err != nil {
		return nil, "", fmt.Errorf("p2p server mTLS: %w", err)
	}
	cn, err := PeerCNFromConn(tlsConn)
	if err != nil {
		_ = tlsConn.Close()
		return nil, "", err
	}
	return tlsConn, cn, nil
}

// ServerAccept inspects the leading bytes of a passive P2P byte stream. A TLS
// record triggers the full mTLS server handshake. A legacy plaintext stream is
// returned untouched when optional is true; when optional is false (required)
// plaintext is rejected. With no local identity a TLS-initiating peer fails
// closed, and required plaintext also fails closed.
func ServerAccept(conn net.Conn, optional bool, timeout time.Duration) (net.Conn, string, error) {
	if timeout <= 0 {
		timeout = DefaultP2PHandshakeTimeout
	}
	br := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	stop := closeOnTimeout(conn, timeout)
	prefix, err := br.Peek(2)
	stop()
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		return nil, "", fmt.Errorf("p2p server sniff: %w", err)
	}
	if IsTLSRecordPrefix(prefix) {
		return ServerHandshake(&bufferedConn{Conn: conn, r: br}, Current(), timeout)
	}
	if !optional {
		return nil, "", ErrP2PPlaintextRejected
	}
	return &bufferedConn{Conn: conn, r: br}, "", nil
}

// closeOnTimeout installs a backstop that closes conn when a handshake/sniff
// exceeds timeout. h_tunnel/WebSocket adapters use no-op SetDeadline, so the
// deadline alone cannot unblock them; closing the connection does. The returned
// stop must be called once the operation finishes.
func closeOnTimeout(conn net.Conn, timeout time.Duration) func() {
	if timeout <= 0 {
		timeout = DefaultP2PHandshakeTimeout
	}
	// Right after the deadline: platforms that honor deadlines fail first; the
	// close is the backstop for adapters that ignore them.
	timer := time.AfterFunc(timeout+time.Second, func() { _ = conn.Close() })
	return func() { timer.Stop() }
}

// bufferedConn replays the bytes consumed by the sniff through the connection.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }
