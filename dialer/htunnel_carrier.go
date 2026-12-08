package dialer

import (
	"context"
	"fmt"
	"net"

	"phaethon/config"
	"phaethon/frame"
	"phaethon/reverse"
	"phaethon/util"
)

// htCarrier is the carrier implementation behind the h_tunnel BindStrategy:
// the same per-proxy selection (PHAETHON_HT_WS) drives normal target dialing
// and the P2P/MESH handshake, so WebSocket is a polymorphic carrier rather
// than a mesh-only special case.
type htCarrier interface {
	Name() string
	DialTarget(ctx context.Context, host string, port int) (net.Conn, error)
	DialP2P() (frame.FrameTransport, error)
	// DialBIND opens a reverse/data or control channel (BindModeData /
	// BindModeControl). P2P sessions use DialP2P instead so that the WS
	// carrier can run them as persistent frame transports.
	DialBIND(ctx context.Context, mode BindMode, dstAddr string) (net.Conn, error)
}

// newHTCarrier picks the carrier for a proxy. Default is try-WS-first with an
// HTTP fallback on handshake failure; PHAETHON_HT_WS=0 forces HTTP, while a
// comma-separated proxy-name list restricts WS to those proxies.
func newHTCarrier(p *config.Proxy) htCarrier {
	if wsEnabledFor(p.Name) {
		return &wsCarrier{p: p}
	}
	return &httpCarrier{p: p}
}

type httpCarrier struct{ p *config.Proxy }

func (c *httpCarrier) Name() string { return "http" }

func (c *httpCarrier) DialTarget(ctx context.Context, host string, port int) (net.Conn, error) {
	d := &HTunnelDialer{BaseDialer: BaseDialer{Proxy: c.p}}
	return d.dialHTunnel("CONN", host, port)
}

func (c *httpCarrier) DialP2P() (frame.FrameTransport, error) {
	return dialActiveP2P(c.p, func(secure bool) (frame.FrameTransport, error) {
		return dialHTP2PHTTP(c.p, secure)
	})
}

func (c *httpCarrier) DialBIND(ctx context.Context, mode BindMode, dstAddr string) (net.Conn, error) {
	switch mode {
	case BindModeData:
		return dialHTunnelBIND(c.p, dstAddr, reverse.BindPortData)
	case BindModeControl:
		return dialHTunnelBIND(c.p, c.p.Server, reverse.BindPortControl)
	default:
		return nil, fmt.Errorf("htunnel-http: unsupported BIND mode %d", mode)
	}
}

type wsCarrier struct{ p *config.Proxy }

func (c *wsCarrier) Name() string { return "ws" }

func (c *wsCarrier) DialTarget(ctx context.Context, host string, port int) (net.Conn, error) {
	crypto := util.NewHTunnelCrypto(c.p.Password)
	return dialWSTarget(ctx, c.p, crypto, host, port)
}

func (c *wsCarrier) DialP2P() (frame.FrameTransport, error) {
	crypto := util.NewHTunnelCrypto(c.p.Password)
	return dialActiveP2P(c.p, func(secure bool) (frame.FrameTransport, error) {
		return dialP2PWebSocket(c.p, crypto, secure)
	})
}

func (c *wsCarrier) DialBIND(ctx context.Context, mode BindMode, dstAddr string) (net.Conn, error) {
	crypto := util.NewHTunnelCrypto(c.p.Password)
	switch mode {
	case BindModeData:
		return dialWSBind(ctx, c.p, crypto, dstAddr, reverse.BindPortData)
	case BindModeControl:
		return dialWSBind(ctx, c.p, crypto, c.p.Server, reverse.BindPortControl)
	default:
		return nil, fmt.Errorf("htunnel-ws: unsupported BIND mode %d", mode)
	}
}

// dialHTP2PHTTP is the HTTP P2P handshake: always the v1 BIND stream wrapped
// as a frame transport. MESH is not a session base — it is a session-level
// data leg (meshLegTransport) layered above the base, so the P2P stream shape
// is always BIND regardless of v1/v2. When secure is true the inner
// node-identity mTLS handshake runs before framing.
func dialHTP2PHTTP(p *config.Proxy, secure bool) (frame.FrameTransport, error) {
	conn, err := dialHTunnelBIND(p, p.Server, reverse.BindPortP2P)
	if err != nil {
		return nil, err
	}
	if secure {
		secured, cn, fp, err := secureActiveConn(conn, p)
		if err != nil {
			conn.Close()
			return nil, err
		}
		return wrapSecuredP2PFrame(meshLegBaseTransport{frame.NewStreamTransport(secured)}, cn, fp, true), nil
	}
	return meshLegBaseTransport{frame.NewStreamTransport(conn)}, nil
}

// meshLegBaseTransport marks a P2P base dialed over the HTTP/BIND carrier. Only
// this base can serve X-L POST/GET data legs; the WS carrier already carries
// control and data on one socket, so it deliberately does not set the marker.
type meshLegBaseTransport struct{ frame.FrameTransport }

func (meshLegBaseTransport) SupportsMeshLeg() bool { return true }

func (t meshLegBaseTransport) PeerCN() string {
	if c, ok := t.FrameTransport.(interface{ PeerCN() string }); ok {
		return c.PeerCN()
	}
	return ""
}

// dialHTP2PWithFallback selects the carrier for the P2P handshake, falling
// back to HTTP when the WebSocket handshake fails. The HTTP attempt applies the
// same identity policy — a WS failure never downgrades the identity layer.
func dialHTP2PWithFallback(p *config.Proxy) (frame.FrameTransport, error) {
	c := newHTCarrier(p)
	tr, err := c.DialP2P()
	if err == nil || c.Name() != "ws" {
		return tr, err
	}
	markHTCarrierResult(p.Name, false)
	util.LogModuleWarn("htunnel", "websocket mesh handshake failed, falling back to http: proxy=%s err=%v", p.Name, err)
	return (&httpCarrier{p: p}).DialP2P()
}

// dialHTWithFallback is the normal-target counterpart of dialHTP2PWithFallback.
func (d *HTunnelDialer) dialHTWithFallback(ctx context.Context, host string, port int) (net.Conn, error) {
	c := newHTCarrier(d.Proxy)
	conn, err := c.DialTarget(ctx, host, port)
	if err == nil || c.Name() != "ws" {
		return conn, err
	}
	util.LogModuleWarn("htunnel", "websocket target dial failed, falling back to http: proxy=%s err=%v", d.Proxy.Name, err)
	markHTCarrierResult(d.Proxy.Name, false)
	return (&httpCarrier{p: d.Proxy}).DialTarget(ctx, host, port)
}

// dialHTBINDWithFallback is the BIND-channel counterpart: WS when the proxy
// carrier supports it, HTTP otherwise (including WS handshake failure).
func dialHTBINDWithFallback(ctx context.Context, p *config.Proxy, mode BindMode, dstAddr string) (net.Conn, error) {
	c := newHTCarrier(p)
	conn, err := c.DialBIND(ctx, mode, dstAddr)
	if err == nil || c.Name() != "ws" {
		return conn, err
	}
	util.LogModuleWarn("htunnel", "websocket bind dial failed, falling back to http: proxy=%s mode=%d err=%v", p.Name, mode, err)
	markHTCarrierResult(p.Name, false)
	return (&httpCarrier{p: p}).DialBIND(ctx, mode, dstAddr)
}
