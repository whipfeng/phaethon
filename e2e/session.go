package e2e

import (
	"crypto/cipher"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"time"

	"phaethon/identity"
)

const (
	handshakeTimeout = 30 * time.Second
	confirmTimeout   = 10 * time.Second
	maxConfirmPacket = 4096

	exporterC2S = "phaethon-e2e c2s v1"
	exporterS2C = "phaethon-e2e s2c v1"
	exporterSID = "phaethon-e2e sid v1"
)

var (
	ErrPeerIdentity = errors.New("e2e: peer identity rejected")
	ErrHandshake    = errors.New("e2e: handshake failed")
	ErrBadSession   = errors.New("e2e: packet for another session")
	ErrReplay       = errors.New("e2e: replayed or stale packet")
)

// HandshakeConfig describes one side of the E2E session handshake.
type HandshakeConfig struct {
	// Certificate is this node's identity certificate (clientAuth+serverAuth).
	Certificate tls.Certificate
	// RootCAs is the mesh CA pool used to verify the peer chain.
	RootCAs *x509.CertPool
	// ExpectedPeer, when non-empty, requires the peer certificate CN to match.
	ExpectedPeer string
	// VerifyPeer, when non-nil, authorizes the peer certificate (CN+fingerprint),
	// typically against the CA roster.
	VerifyPeer func(nodeID, fingerprint string) bool
	// Caps overrides the advertised capabilities; nil uses DefaultCapabilities.
	Caps *Capabilities
	// AEADs overrides the advertised algorithm preference list. The negotiated
	// algorithm is the first local entry the peer also supports.
	AEADs []uint8
	// NewAEAD overrides the cipher factory (mainly for tests). nil uses the
	// built-in AES-GCM / ChaCha20-Poly1305 implementations.
	NewAEAD func(alg uint8, key []byte) (cipher.AEAD, error)
	// Recover asks the passive side to replay its recent small packets after
	// this handshake (set by the side that detected an unknown session).
	Recover bool
}

// Session is an authenticated, per-direction AEAD channel between two nodes.
type Session struct {
	SessionID       uint64
	SessionIndex    uint32
	PeerNodeID      string
	PeerFingerprint string
	AEADAlg         uint8
	Caps            Negotiated
	// PeerRecovered is set when the peer asked us to replay our recent small
	// packets after this handshake (it detected an unknown session).
	PeerRecovered bool

	sendAEAD cipher.AEAD
	recvAEAD cipher.AEAD
	keyPhase uint8

	sendPN     atomic.Uint64
	recvWindow ReplayWindow
}

func (c *HandshakeConfig) localCapabilities() Capabilities {
	var caps Capabilities
	if c.Caps != nil {
		caps = c.Caps.normalize()
	} else {
		caps = DefaultCapabilities()
		if len(c.AEADs) > 0 {
			caps.AEADs = c.AEADs
		}
	}
	caps.Recover = c.Recover
	return caps
}

func newAEADFor(alg uint8, key []byte) (cipher.AEAD, error) {
	switch alg {
	case AEADAESGCM:
		return NewAESGCM(key)
	case AEADChaCha20Poly1305:
		return NewChaCha20Poly1305(key)
	default:
		return nil, fmt.Errorf("%w: algorithm %d", ErrNoCommonAEAD, alg)
	}
}

// Dial runs the active side of the E2E handshake over conn.
func Dial(conn net.Conn, cfg HandshakeConfig) (*Session, error) {
	return handshake(conn, cfg, true)
}

// Accept runs the passive side of the E2E handshake over conn.
func Accept(conn net.Conn, cfg HandshakeConfig) (*Session, error) {
	return handshake(conn, cfg, false)
}

func handshake(conn net.Conn, cfg HandshakeConfig, client bool) (*Session, error) {
	if len(cfg.Certificate.Certificate) == 0 || cfg.RootCAs == nil {
		return nil, fmt.Errorf("%w: missing certificate or CA pool", ErrHandshake)
	}

	verify := func(cs tls.ConnectionState) error {
		fp, err := verifyPeerConnState(cs, cfg.RootCAs)
		if err != nil {
			return err
		}
		cn := cs.PeerCertificates[0].Subject.CommonName
		if cfg.ExpectedPeer != "" && cn != cfg.ExpectedPeer {
			return fmt.Errorf("%w: CN %q != expected %q", ErrPeerIdentity, cn, cfg.ExpectedPeer)
		}
		if cfg.VerifyPeer != nil && !cfg.VerifyPeer(cn, fp) {
			return fmt.Errorf("%w: %q not authorized by roster", ErrPeerIdentity, cn)
		}
		return nil
	}

	tlsCfg := &tls.Config{
		Certificates:       []tls.Certificate{cfg.Certificate},
		MinVersion:         tls.VersionTLS13,
		MaxVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // replaced by VerifyConnection below
		VerifyConnection:   verify,
	}
	if !client {
		// The passive side must always authenticate the initiator.
		tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
		tlsCfg.ClientCAs = cfg.RootCAs
	}

	var tlsConn *tls.Conn
	if client {
		tlsConn = tls.Client(conn, tlsCfg)
	} else {
		tlsConn = tls.Server(conn, tlsCfg)
	}

	// Close the raw transport on every failure path. tls.Conn.Close can block on
	// a failed handshake waiting for the peer to drain close_notify, which would
	// leave both sides stuck until the timeout.
	success := false
	defer func() {
		if !success {
			_ = conn.Close()
		}
	}()

	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	stop := closeOnTimeout(conn, handshakeTimeout)
	err := tlsConn.Handshake()
	stop()
	_ = conn.SetDeadline(time.Time{})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrHandshake, err)
	}

	// Capability exchange is authenticated by the TLS channel. Both sides write
	// first; TCP/stream buffering keeps this deadlock-free.
	_ = conn.SetDeadline(time.Now().Add(confirmTimeout))
	localCaps := cfg.localCapabilities()
	capsBytes, err := marshalCapabilities(localCaps)
	if err != nil {
		return nil, err
	}
	if err := writeFramed(tlsConn, capsBytes); err != nil {
		return nil, fmt.Errorf("%w: send caps: %v", ErrHandshake, err)
	}
	peerCapsBytes, err := readFramed(tlsConn, maxConfirmPacket)
	if err != nil {
		return nil, fmt.Errorf("%w: recv caps: %v", ErrHandshake, err)
	}
	peerCaps, err := unmarshalCapabilities(peerCapsBytes)
	if err != nil {
		return nil, err
	}
	neg, err := negotiate(localCaps, peerCaps)
	if err != nil {
		return nil, err
	}

	cs := tlsConn.ConnectionState()
	leaf := cs.PeerCertificates[0]
	fp := fmt.Sprintf("%x", sha256.Sum256(leaf.Raw))
	cn := leaf.Subject.CommonName

	sidRaw, err := cs.ExportKeyingMaterial(exporterSID, nil, 8)
	if err != nil {
		return nil, fmt.Errorf("%w: export sid: %v", ErrHandshake, err)
	}
	sid := binary.BigEndian.Uint64(sidRaw)
	if sid == 0 {
		sid = 1
	}
	// The wire only carries a 32-bit session index (like WireGuard's receiver
	// index); the full 64-bit id stays local for logging.
	index := uint32(sid)
	if index == 0 {
		index = 1
	}
	c2s, err := cs.ExportKeyingMaterial(exporterC2S, nil, KeyLen)
	if err != nil {
		return nil, fmt.Errorf("%w: export c2s: %v", ErrHandshake, err)
	}
	s2c, err := cs.ExportKeyingMaterial(exporterS2C, nil, KeyLen)
	if err != nil {
		return nil, fmt.Errorf("%w: export s2c: %v", ErrHandshake, err)
	}

	factory := cfg.NewAEAD
	if factory == nil {
		factory = newAEADFor
	}
	sendKey, recvKey := c2s, s2c
	if !client {
		sendKey, recvKey = s2c, c2s
	}
	sendAEAD, err := factory(neg.AEAD, sendKey)
	if err != nil {
		return nil, err
	}
	recvAEAD, err := factory(neg.AEAD, recvKey)
	if err != nil {
		return nil, err
	}

	sess := &Session{
		SessionID:       sid,
		SessionIndex:    index,
		PeerNodeID:      cn,
		PeerFingerprint: fp,
		AEADAlg:         neg.AEAD,
		Caps:            neg,
		PeerRecovered:   peerCaps.Recover,
		sendAEAD:        sendAEAD,
		recvAEAD:        recvAEAD,
	}
	// TLS 1.3 lets the initiator finish before the passive side's
	// VerifyConnection rejects it. The confirmation exchange makes both sides
	// agree (and proves the exported keys work) before returning the session.
	if err := sess.confirm(tlsConn, client, neg); err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	success = true
	return sess, nil
}

type confirmMessage struct {
	Role       string `json:"role"`
	Version    uint8  `json:"v"`
	AEAD       uint8  `json:"aead"`
	Flags      uint32 `json:"flags"`
	MaxPayload uint32 `json:"max"`
}

func newConfirmMessage(role string, neg Negotiated) confirmMessage {
	return confirmMessage{
		Role:       role,
		Version:    neg.Version,
		AEAD:       neg.AEAD,
		Flags:      neg.Flags,
		MaxPayload: neg.MaxPayload,
	}
}

// confirm exchanges one sealed control packet in each direction. The client
// speaks first; the server only returns after authorizing the client. The
// payload binds the negotiated capability set, so a downgrade on either side is
// detected even after TLS completes.
func (s *Session) confirm(conn net.Conn, client bool, neg Negotiated) error {
	_ = conn.SetDeadline(time.Now().Add(confirmTimeout))
	defer conn.SetDeadline(time.Time{})

	sendRole, expectRole := "client", "server"
	if !client {
		sendRole, expectRole = "server", "client"
	}
	send := newConfirmMessage(sendRole, neg)

	if client {
		if err := s.sendConfirm(conn, send); err != nil {
			return err
		}
		return s.recvConfirm(conn, expectRole, neg)
	}
	if err := s.recvConfirm(conn, expectRole, neg); err != nil {
		return err
	}
	return s.sendConfirm(conn, send)
}

func (s *Session) sendConfirm(conn net.Conn, msg confirmMessage) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("%w: marshal confirm: %v", ErrHandshake, err)
	}
	pkt, err := s.Seal(0, payload)
	if err != nil {
		return fmt.Errorf("%w: seal confirm: %v", ErrHandshake, err)
	}
	if err := writeFramed(conn, pkt); err != nil {
		return fmt.Errorf("%w: send confirm: %v", ErrHandshake, err)
	}
	return nil
}

func (s *Session) recvConfirm(conn net.Conn, expectRole string, neg Negotiated) error {
	pkt, err := readFramed(conn, maxConfirmPacket)
	if err != nil {
		return fmt.Errorf("%w: recv confirm: %v", ErrHandshake, err)
	}
	_, payload, err := s.Open(pkt)
	if err != nil {
		return fmt.Errorf("%w: open confirm: %v", ErrHandshake, err)
	}
	var got confirmMessage
	if err := json.Unmarshal(payload, &got); err != nil {
		return fmt.Errorf("%w: parse confirm: %v", ErrHandshake, err)
	}
	if got.Role != expectRole || got.Version != neg.Version || got.AEAD != neg.AEAD ||
		got.Flags != neg.Flags || got.MaxPayload != neg.MaxPayload {
		return fmt.Errorf("%w: peer=%+v local=%+v", ErrConfirmMismatch, got, neg)
	}
	return nil
}

func writeFramed(conn net.Conn, pkt []byte) error {
	if len(pkt) > maxConfirmPacket {
		return fmt.Errorf("frame too large: %d", len(pkt))
	}
	var hdr [2]byte
	binary.BigEndian.PutUint16(hdr[:], uint16(len(pkt)))
	if _, err := conn.Write(hdr[:]); err != nil {
		return err
	}
	_, err := conn.Write(pkt)
	return err
}

func readFramed(conn net.Conn, max int) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(hdr[:]))
	if n > max {
		return nil, fmt.Errorf("frame too large: %d", n)
	}
	pkt := make([]byte, n)
	if _, err := io.ReadFull(conn, pkt); err != nil {
		return nil, err
	}
	return pkt, nil
}

// Seal encrypts a complete original IP packet into one E2E packet.
func (s *Session) Seal(flowID uint32, plaintext []byte) ([]byte, error) {
	return s.SealFragment(flowID, nil, plaintext)
}

// SealFragment seals one E2E-layer fragment (frag may be nil).
func (s *Session) SealFragment(flowID uint32, frag *Fragment, plaintext []byte) ([]byte, error) {
	pn := s.sendPN.Add(1)
	h := Header{
		Version:      Version,
		KeyPhase:     s.keyPhase,
		SessionIndex: s.SessionIndex,
		FlowID:       flowID,
		PacketNumber: pn,
		Frag:         frag,
	}
	return Seal(s.sendAEAD, h, plaintext)
}

// Open authenticates and decrypts one E2E packet, enforcing session binding and
// replay protection.
func (s *Session) Open(packet []byte) (Header, []byte, error) {
	h, pt, err := Open(s.recvAEAD, packet)
	if err != nil {
		return Header{}, nil, err
	}
	if h.SessionIndex != s.SessionIndex {
		return Header{}, nil, ErrBadSession
	}
	if !s.recvWindow.Accept(h.PacketNumber) {
		return Header{}, nil, ErrReplay
	}
	return h, pt, nil
}

func verifyPeerConnState(cs tls.ConnectionState, roots *x509.CertPool) (string, error) {
	if len(cs.PeerCertificates) == 0 {
		return "", fmt.Errorf("%w: peer sent no certificate", ErrPeerIdentity)
	}
	leaf := cs.PeerCertificates[0]
	if err := identity.ValidPeerCN(leaf.Subject.CommonName); err != nil {
		return "", fmt.Errorf("%w: %v", ErrPeerIdentity, err)
	}
	intermediates := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		intermediates.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		return "", fmt.Errorf("%w: chain not trusted: %v", ErrPeerIdentity, err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(leaf.Raw)), nil
}

// closeOnTimeout is a backstop for transports that ignore SetDeadline.
func closeOnTimeout(conn net.Conn, timeout time.Duration) func() {
	timer := time.AfterFunc(timeout+time.Second, func() { _ = conn.Close() })
	return func() { timer.Stop() }
}
