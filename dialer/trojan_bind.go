package dialer

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"time"

	"phaethon/config"
	"phaethon/frame"
	"phaethon/identity"
	"phaethon/reverse"
)

// trojanBindStrategy implements BindStrategy for the trojan protocol.
// TLS handshake + Trojan BIND with mode-specific DST.PORT (mirrors the
// server-side reverse.BindPort* semantics so no server changes needed).
type trojanBindStrategy struct{}

func (trojanBindStrategy) Bind(ctx context.Context, p *config.Proxy, mode BindMode, dstAddr string) (*BindResult, error) {
	if mode == BindModeP2P {
		// The outer Trojan TLS authenticates the server transport; the inner
		// node-identity mTLS proves which mesh node is on the other end.
		tr, err := dialActiveP2P(p, func(secure bool) (frame.FrameTransport, error) {
			return trojanOpenP2P(p, secure)
		})
		if err != nil {
			return nil, err
		}
		return &BindResult{Frame: tr, Mode: mode}, nil
	}

	port := portForMode(mode)
	addr := dstAddr
	// BIND for control targets the proxy's own server (which IS the registry
	// on the other side). BIND for data uses the caller-supplied dstAddr as the
	// reverse address to validate.
	if mode != BindModeData {
		addr = p.Server
	}

	rawConn, err := dialToProxyServer(p)
	if err != nil {
		return nil, fmt.Errorf("trojan: connect to %s:%d fail: %w", p.Server, p.Port, err)
	}

	tlsConn, err := trojanTLSHandshake(rawConn, p)
	if err != nil {
		rawConn.Close()
		return nil, err
	}

	// Trojan BIND command: CMD=0x02 (BIND). dstPort carries the mode.
	if err := sendTrojanBindRequest(tlsConn, p, 0x02, addr, port); err != nil {
		tlsConn.Close()
		return nil, err
	}

	return &BindResult{Conn: tlsConn, Mode: mode}, nil
}

// trojanOpenP2P opens one P2P carrier connection (outer Trojan TLS + BIND
// PORT=2). When secure is true it also runs the inner node-identity mTLS.
func trojanOpenP2P(p *config.Proxy, secure bool) (frame.FrameTransport, error) {
	rawConn, err := dialToProxyServer(p)
	if err != nil {
		return nil, fmt.Errorf("trojan: connect to %s:%d fail: %w", p.Server, p.Port, err)
	}
	tlsConn, err := trojanTLSHandshake(rawConn, p)
	if err != nil {
		rawConn.Close()
		return nil, err
	}
	if err := sendTrojanBindRequest(tlsConn, p, 0x02, p.Server, portForMode(BindModeP2P)); err != nil {
		tlsConn.Close()
		return nil, err
	}
	if secure {
		secured, cn, fp, err := secureActiveConn(tlsConn, p)
		if err != nil {
			tlsConn.Close()
			return nil, err
		}
		return wrapSecuredP2PFrame(frame.NewStreamTransport(secured), cn, fp, false), nil
	}
	return frame.NewStreamTransport(tlsConn), nil
}

func (trojanBindStrategy) SupportsP2P() bool { return true }

func init() {
	RegisterBindStrategy(config.ProxyTROJAN, trojanBindStrategy{})
}

// trojanTLSHandshake is the protocol-level TLS bootstrap, identical to
// TrojanDialer.TLSHandshake but decoupled from the dialer receiver so the
// BindStrategy can run without instantiating one.
func trojanTLSHandshake(conn net.Conn, p *config.Proxy) (*tls.Conn, error) {
	tlsConf := &tls.Config{
		InsecureSkipVerify: p.SkipCertVerify,
	}
	if !p.SkipCertVerify {
		if id := identity.Current(); id != nil {
			tlsConf.RootCAs = id.RootCAs()
		}
	}
	sni := p.Sni
	if sni == "" {
		sni = p.Servername
	}
	if sni == "" {
		sni = p.Server
	}
	if sni != "" {
		tlsConf.ServerName = sni
	}
	tlsConn := tls.Client(conn, tlsConf)
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := tlsConn.Handshake(); err != nil {
		return nil, fmt.Errorf("trojan: TLS handshake fail: %w", err)
	}
	tlsConn.SetDeadline(time.Time{})
	return tlsConn, nil
}

// sendTrojanBindRequest is a thin protocol-level shim that mirrors
// TrojanDialer.SendTrojanRequestWithCmd but lives in the bind package.
func sendTrojanBindRequest(conn net.Conn, p *config.Proxy, cmd byte, dstAddr string, dstPort int) error {
	// Reuse the existing method on a throwaway dialer — the receiver is
	// only used for the proxy reference.
	d := &TrojanDialer{BaseDialer: BaseDialer{Proxy: p}}
	return d.SendTrojanRequestWithCmd(conn, cmd, dstAddr, dstPort)
}

// portForMode converts a BindMode to the wire-level DST.PORT value the
// reverse server reads to dispatch control/data/p2p channels.
func portForMode(mode BindMode) int {
	switch mode {
	case BindModeData:
		return reverse.BindPortData
	case BindModeControl:
		return reverse.BindPortControl
	case BindModeP2P:
		return reverse.BindPortP2P
	default:
		return reverse.BindPortData
	}
}
