package server

import (
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/websocket"

	"phaethon/db"
	"phaethon/dialer"
	"phaethon/frame"
	"phaethon/identity"
	"phaethon/reverse"
	"phaethon/util"
)

// wsRawConnKey carries the accepted net.Conn from http.Server.ConnContext into
// the WebSocket handler so the WS carrier can tune TCP_NOTSENT_LOWAT.
type wsRawConnKey struct{}

// htServerWSDisabledFor reports whether THIS htunnel server instance must
// refuse WebSocket upgrades: test switch PHAETHON_HT_SERVER_NO_WS.
//   - "1"/"true"/"on"          → refuse on every h_tunnel server (blanket)
//   - comma-separated ports    → refuse only on the listed ports (scoped; lets
//     one test server degrade while production endpoints on the same node keep
//     their WS path intact)
//   - unset/"0"                → serve WS normally (production semantics)
func htServerWSDisabledFor(port int) bool {
	v := strings.TrimSpace(os.Getenv("PHAETHON_HT_SERVER_NO_WS"))
	if v == "" {
		return false
	}
	switch strings.ToLower(v) {
	case "0", "off", "false", "no", "none", "disable", "disabled":
		return false
	case "1", "true", "on", "all":
		return true
	}
	for _, p := range strings.Split(v, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil && n == port {
			return true
		}
	}
	return false
}

// handleMeshWebSocket upgrades an h_tunnel HTTP request to a persistent
// WebSocket. Three modes share the same carrier, dispatched by headers:
//   - bind (X-C: BIND): reverse data / control channel (PORT 0/1/2);
//   - target (X-H/X-P present): a normal proxy connection spliced to the target
//     socket, used when the proxy itself is the WebSocket carrier;
//   - mesh (no target headers): one P2P session, length-prefixed frame batches.
func (s *HTunnelServer) handleMeshWebSocket(w http.ResponseWriter, r *http.Request) {
	crypto := util.NewHTunnelCrypto(s.Password)
	if r.Header.Get(dialer.HeaderCommand) == "BIND" {
		s.handleBindWebSocket(w, r, crypto)
		return
	}
	if r.Header.Get(dialer.HeaderTargetHost) != "" {
		s.handleTargetWebSocket(w, r, crypto)
		return
	}
	websocket.Handler(func(ws *websocket.Conn) {
		raw, _ := r.Context().Value(wsRawConnKey{}).(net.Conn)
		s.serveP2PMeshWebSocket(ws, raw, crypto, r.RemoteAddr)
	}).ServeHTTP(w, r)
}

// serveP2PMeshWebSocket turns one mesh WebSocket into a P2P session. The first
// decrypted WebSocket message is sniffed for an inner TLS record: a TLS peer
// must complete full mutual identity authentication, while a legacy plaintext
// peer is accepted only when the mapping is p2p-identity-optional (the already
// received message is replayed into the frame transport unchanged).
func (s *HTunnelServer) serveP2PMeshWebSocket(ws *websocket.Conn, raw net.Conn, crypto *util.HTunnelCrypto, remoteAddr string) {
	ws.MaxPayloadBytes = 32 << 20

	var msg []byte
	if err := websocket.Message.Receive(ws, &msg); err != nil {
		return
	}
	plain, err := crypto.OpenBody(msg)
	if err != nil {
		util.LogModuleWarn("p2p", "[HT-WS] mesh websocket body open failed from %s: %v", remoteAddr, err)
		ws.Close()
		return
	}

	if identity.IsTLSRecordPrefix(plain) {
		conn := &wsServerConn{Conn: ws, crypto: crypto, buf: append([]byte(nil), plain...)}
		secured, peerCN, herr := identity.ServerHandshake(conn, identity.Current(), 0)
		if herr != nil {
			util.LogModuleWarn("p2p", "[HT-WS] inner mTLS rejected from %s: %v", remoteAddr, herr)
			conn.Close()
			return
		}
		util.LogModuleInfo("htunnel", "[HT-WS] mesh websocket established (mTLS peerCN=%s): %s", peerCN, remoteAddr)
		peerFingerprint := ""
		if tlsConn, ok := secured.(*tls.Conn); ok {
			peerFingerprint, _ = identity.PeerFingerprintFromConn(tlsConn)
		}
		// WS base: data stays on WS, so this link never advertises a MESH leg.
		// The TLS handshake runs in-band over wsServerConn, so raw is the only
		// handle on the TCP socket; attach it so the server side gets the same
		// adaptive NOTSENT_LOWAT bound as the direct WS carrier.
		var tr frame.FrameTransport = frame.NewStreamTransport(secured)
		tr = frame.NewBacklogTunedTransport(tr, raw)
		s.serveP2PTransport(tr, "mesh-ws:"+remoteAddr, false, peerCN, peerFingerprint)
		return
	}

	if !s.Mapping.IsP2PIdentityOptional() {
		util.LogModuleWarn("p2p", "[HT-WS] plaintext mesh websocket rejected from %s (p2p-identity-optional=false)", remoteAddr)
		ws.Close()
		return
	}

	tr := frame.NewWSTransport(ws, raw, crypto.SealBody, crypto.OpenBody)
	tr.PrependRecv(plain)
	util.LogModuleInfo("htunnel", "[HT-WS] mesh websocket established (legacy plaintext): %s", remoteAddr)
	s.serveP2PTransport(tr, "mesh-ws:"+remoteAddr, false, "", "")
}

// serveP2PTransport starts one P2P session and keeps the WebSocket alive until
// the transport owner closes it. handleP2PTransport blocks for a primary
// session but returns immediately when the first frame is a StripeAttach
// (ownership moves to the existing session's stripe layer), so returning from
// the handler must not close the socket early.
func (s *HTunnelServer) serveP2PTransport(tr frame.FrameTransport, address string, meshCapable bool, peerCN, peerFingerprint string) {
	cw := &closeWatch{FrameTransport: tr, done: make(chan struct{})}
	go handleP2PTransport(cw, address, s.Password, meshCapable, peerCN, peerFingerprint)
	<-cw.done
}

// closeWatch closes done exactly once when the owned transport is closed.
type closeWatch struct {
	frame.FrameTransport
	done chan struct{}
	once sync.Once
}

func (c *closeWatch) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.FrameTransport.Close()
}

// handleTargetWebSocket serves one normal (non-mesh) proxy connection over a
// WebSocket: the target comes from the same encrypted X-H/X-P headers the HTTP
// carrier uses, then bytes are spliced in both directions.
// handleBindWebSocket serves one BIND channel (reverse data / control) over a
// WebSocket. It mirrors handleConnectionRequest's reverse semantics: the same
// encrypted headers select the address and the bind port, and the handler runs
// against a byte-stream net.Conn backed by WS messages.
func (s *HTunnelServer) handleBindWebSocket(w http.ResponseWriter, r *http.Request, crypto *util.HTunnelCrypto) {
	address, err := crypto.OpenHeader(r.Header.Get(dialer.HeaderTargetHost))
	if err != nil || address == "" {
		http.Error(w, "", http.StatusBadRequest)
		return
	}
	portStr, err := crypto.OpenHeader(r.Header.Get(dialer.HeaderTargetPort))
	if err != nil {
		http.Error(w, "", http.StatusBadRequest)
		return
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > reverse.BindPortP2P {
		http.Error(w, "", http.StatusBadRequest)
		return
	}
	if port == reverse.BindPortData && !db.HasReverseAddress(address) {
		http.Error(w, "", http.StatusForbidden)
		return
	}

	websocket.Handler(func(ws *websocket.Conn) {
		ws.MaxPayloadBytes = 32 << 20
		conn := &wsServerConn{Conn: ws, crypto: crypto}
		defer conn.Close()
		util.LogModuleInfo("htunnel", "[HT-WS] bind websocket %s: dst=%s port=%d", r.RemoteAddr, address, port)

		done := make(chan struct{})
		go func() {
			defer close(done)
			switch port {
			case reverse.BindPortControl:
				handleControlConnection(conn, address)
			case reverse.BindPortP2P:
				handleP2PConnection(conn, address, s.Password, false, s.Mapping.IsP2PIdentityOptional())
			default:
				reverse.HandleReverseConnection(conn, address)
			}
		}()
		<-done
	}).ServeHTTP(w, r)
}

// wsServerConn adapts the message-oriented WebSocket to a net.Conn byte stream
// on the server side (the mirror of dialer.wsTargetConn).
type wsServerConn struct {
	*websocket.Conn
	crypto *util.HTunnelCrypto

	mu       sync.Mutex
	buf      []byte
	closeOne sync.Once
}

func (c *wsServerConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := websocket.Message.Send(c.Conn, c.crypto.SealBody(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *wsServerConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.buf) > 0 {
		n := copy(p, c.buf)
		c.buf = c.buf[n:]
		return n, nil
	}
	var msg []byte
	if err := websocket.Message.Receive(c.Conn, &msg); err != nil {
		return 0, err
	}
	plain, err := c.crypto.OpenBody(msg)
	if err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	n := copy(p, plain)
	if n < len(plain) {
		c.buf = append([]byte(nil), plain[n:]...)
	}
	return n, nil
}

func (c *wsServerConn) Close() error {
	c.closeOne.Do(func() { _ = c.Conn.Close() })
	return nil
}

func (c *wsServerConn) LocalAddr() net.Addr  { return &net.TCPAddr{} }
func (c *wsServerConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }

func (c *wsServerConn) SetDeadline(time.Time) error      { return nil }
func (c *wsServerConn) SetReadDeadline(time.Time) error  { return nil }
func (c *wsServerConn) SetWriteDeadline(time.Time) error { return nil }

// handleTargetWebSocket serves one normal (non-mesh) proxy connection over a
// WebSocket: the target comes from the same encrypted X-H/X-P headers the HTTP
// carrier uses, then bytes are spliced in both directions.
func (s *HTunnelServer) handleTargetWebSocket(w http.ResponseWriter, r *http.Request, crypto *util.HTunnelCrypto) {
	host, err := crypto.OpenHeader(r.Header.Get(dialer.HeaderTargetHost))
	if err != nil || host == "" {
		http.Error(w, "", http.StatusBadRequest)
		return
	}
	portStr, err := crypto.OpenHeader(r.Header.Get(dialer.HeaderTargetPort))
	if err != nil {
		http.Error(w, "", http.StatusBadRequest)
		return
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		http.Error(w, "", http.StatusBadRequest)
		return
	}
	websocket.Handler(func(ws *websocket.Conn) {
		target, derr := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 10*time.Second)
		if derr != nil {
			util.LogModuleWarn("htunnel", "[HT-WS] target dial fail %s:%d: %v", host, port, derr)
			return
		}
		defer target.Close()
		util.LogModuleInfo("htunnel", "[HT-WS] target websocket %s -> %s:%d", r.RemoteAddr, host, port)

		go func() {
			for {
				var msg []byte
				if err := websocket.Message.Receive(ws, &msg); err != nil {
					return
				}
				if len(msg) == 0 {
					continue
				}
				plain, oerr := crypto.OpenBody(msg)
				if oerr != nil {
					return
				}
				if _, werr := target.Write(plain); werr != nil {
					return
				}
			}
		}()

		buf := make([]byte, 32<<10)
		for {
			n, rerr := target.Read(buf)
			if n > 0 {
				if serr := websocket.Message.Send(ws, crypto.SealBody(buf[:n])); serr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}).ServeHTTP(w, r)
}
