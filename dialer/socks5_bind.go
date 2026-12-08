package dialer

import (
	"context"
	"fmt"

	"phaethon/config"
	"phaethon/frame"
)

// socks5BindStrategy implements BindStrategy for the SOCKS5 protocol.
// Plain SOCKS5 CONNECT/BIND handshake with mode-specific DST.PORT (mirrors
// the server-side reverse.BindPort* semantics so no server changes needed).
type socks5BindStrategy struct{}

func (socks5BindStrategy) Bind(ctx context.Context, p *config.Proxy, mode BindMode, dstAddr string) (*BindResult, error) {
	if mode == BindModeP2P {
		// Inner node-identity mTLS sits between the BIND/PORT=2 handshake and
		// the frame transport; optional mode can fall back to a plaintext dial.
		tr, err := dialActiveP2P(p, func(secure bool) (frame.FrameTransport, error) {
			return socks5OpenP2P(p, secure)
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

	conn, err := dialToProxyServer(p)
	if err != nil {
		return nil, fmt.Errorf("socks5: connect to %s:%d fail: %w", p.Server, p.Port, err)
	}

	// SOCKS5 BIND: CMD=0x02. dstPort carries the mode.
	if err := socks5Handshake(conn, p, addr, port, 0x02, ""); err != nil {
		conn.Close()
		return nil, err
	}

	return &BindResult{Conn: conn, Mode: mode}, nil
}

// socks5OpenP2P opens one P2P carrier connection. When secure is true it also
// runs the inner node-identity mTLS handshake before framing.
func socks5OpenP2P(p *config.Proxy, secure bool) (frame.FrameTransport, error) {
	conn, err := dialToProxyServer(p)
	if err != nil {
		return nil, fmt.Errorf("socks5: connect to %s:%d fail: %w", p.Server, p.Port, err)
	}
	if err := socks5Handshake(conn, p, p.Server, portForMode(BindModeP2P), 0x02, ""); err != nil {
		conn.Close()
		return nil, err
	}
	if secure {
		secured, cn, fp, err := secureActiveConn(conn, p)
		if err != nil {
			conn.Close()
			return nil, err
		}
		return wrapSecuredP2PFrame(frame.NewStreamTransport(secured), cn, fp, false), nil
	}
	return frame.NewStreamTransport(conn), nil
}

func (socks5BindStrategy) SupportsP2P() bool { return true }

func init() {
	RegisterBindStrategy(config.ProxySOCKS5, socks5BindStrategy{})
}
