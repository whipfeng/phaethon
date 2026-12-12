package server

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"time"

	"phaethon/config"
	"phaethon/connlog"
	"phaethon/dialer"
	"phaethon/util"
)

// BaseServer holds fields common to all protocol servers.
type BaseServer struct {
	Mapping *config.Mapping
}

// MeshDialWithModeB dials through mesh and handles Mode B registration automatically.
// The returned conn will unregister from ModeBTable when closed.
// It also handles connlog logging for both success and failure cases.
// Returns the connection and a cleanup function that should be deferred.
func (b *BaseServer) MeshDialWithModeB(dstAddr string, dstPort int, clientAddr string, proto string) (net.Conn, func(), error) {
	inbound := proto + ":" + b.Mapping.Name
	connID := util.NextConnID()

	rec := connlog.Start(inbound, "TCP", clientAddr, dstAddr).Resolve(dstAddr, dstPort, &config.MatchResult{ProxyName: "MESH"})

	conn, fwdKey, err := dialer.MeshDial(dstAddr, dstPort, clientAddr, inbound, b.Mapping)
	if err != nil {
		rec.Fail(err)
		return nil, nil, err
	}
	rec.SetFwdKey(fwdKey)

	// Get the source port assigned by the netstack
	srcPort := uint16(0)
	if localAddr, ok := conn.LocalAddr().(*net.TCPAddr); ok {
		srcPort = uint16(localAddr.Port)
	}

	rec.Establish(connID, nil, false)
	return &modeBConn{Conn: conn, dstAddr: dstAddr, dstPort: dstPort, srcPort: srcPort}, func() { rec.Close() }, nil
}

// modeBConn wraps a net.Conn and unregisters from ModeBTable on Close.
type modeBConn struct {
	net.Conn
	dstAddr string
	dstPort int
	srcPort uint16 // source port assigned by netstack (for ModeBTable lookup)
	closed  bool
}

func (c *modeBConn) Close() error {
	if !c.closed {
		c.closed = true
		dialer.UnregisterModeB(6, c.dstAddr, c.dstPort, c.srcPort)
	}
	return c.Conn.Close()
}

// ConnHandler is the interface for protocol-specific connection handlers.
type ConnHandler interface {
	HandleConn(net.Conn)
}

// Server is the full interface for protocol servers.
type Server interface {
	ConnHandler
	Serve(net.Listener)
}

// configureTCPConn enables TCP keep-alive (30s probe) and disables Nagle's
// algorithm so small interactive packets (handshakes, control frames,
// heartbeats) are sent immediately without ~40ms stalls.
func configureTCPConn(conn net.Conn) {
	// Unwrap TLS to reach the underlying TCP socket.
	if tlsConn, ok := conn.(*tls.Conn); ok {
		if nc := tlsConn.NetConn(); nc != nil {
			conn = nc
		}
	}

	type tcpSetter interface {
		SetKeepAlive(bool) error
		SetKeepAlivePeriod(time.Duration) error
		SetNoDelay(bool) error
	}
	if tc, ok := conn.(tcpSetter); ok {
		tc.SetKeepAlive(true)
		tc.SetKeepAlivePeriod(30 * time.Second)
		tc.SetNoDelay(true)
	}
}

// AcceptLoop runs the standard accept loop for any ConnHandler.
func AcceptLoop(listener net.Listener, handler ConnHandler, name string) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Temporary() {
				util.LogModuleWarn("base", "%s accept temporary error: %v", name, err)
				time.Sleep(5 * time.Millisecond)
				continue
			}
			if errors.Is(err, net.ErrClosed) {
				// Normal shutdown: the listener was closed while Accept was blocked.
				util.LogModuleDebug("base", "%s accept loop closed", name)
				return
			}
			util.LogModuleError("base", "%s accept error: %v", name, err)
			return
		}
		util.LogModuleInfo("base", "%s accepted connection from %s", name, conn.RemoteAddr())
		configureTCPConn(conn)
		go handler.HandleConn(conn)
	}
}

// normalizeListenAddr maps an empty listen address to all interfaces,
// preserving the historical behavior for mappings that do not set one.
func normalizeListenAddr(s string) string {
	if s == "" {
		return "0.0.0.0"
	}
	return s
}

// startTCP creates a TCP listener on the given address/port and starts serving.
func startTCP(listenAddr string, port int, srv Server) (net.Listener, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort(normalizeListenAddr(listenAddr), fmt.Sprintf("%d", port)))
	if err != nil {
		return nil, err
	}
	go srv.Serve(ln)
	return ln, nil
}

// startTLS creates a TLS listener on the given address/port and starts serving.
// The listener presents the node identity certificate (mesh CA-issued) when it
// is deployed; only bootstrap runs without identity/ fall back to an ephemeral
// self-signed certificate.
func startTLS(listenAddr string, port int, srv Server) (net.Listener, error) {
	cert, ok := localTLSCert()
	if !ok {
		var err error
		cert, err = util.GenerateSelfSignedCert()
		if err != nil {
			return nil, err
		}
		util.LogModuleWarn("base", "identity/ not deployed; TLS listener on :%d uses an ephemeral self-signed cert", port)
	}
	ln, err := tls.Listen("tcp", net.JoinHostPort(normalizeListenAddr(listenAddr), fmt.Sprintf("%d", port)), &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		return nil, err
	}
	go srv.Serve(ln)
	return ln, nil
}
