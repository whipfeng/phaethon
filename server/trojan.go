package server

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"phaethon/config"
	"phaethon/connlog"
	"phaethon/db"
	"phaethon/dialer"
	"phaethon/reverse"
	"phaethon/util"
)

// TrojanServer handles Trojan protocol connections
type TrojanServer struct {
	BaseServer
	Password string // SHA224 hex of password
}

func (s *TrojanServer) Serve(listener net.Listener) {
	AcceptLoop(listener, s, "trojan")
}

func (s *TrojanServer) HandleConn(clientConn net.Conn) {
	shouldClose := true
	defer func() {
		if shouldClose {
			clientConn.Close()
		}
	}()

	// Read Trojan request:
	// SHA224(password)[56] + CRLF[2] + CMD[1] + ATYP[1] + DST.ADDR[...] + DST.PORT[2] + CRLF[2]
	passwordBuf := make([]byte, 56)
	if _, err := io.ReadFull(clientConn, passwordBuf); err != nil {
		return
	}
	if string(passwordBuf) != s.Password {
		// Never log the full password hash: it is the credential used for auth.
		util.LogModuleInfo("trojan", "[%s] auth fail from %s (expected fp=%s, got fp=%s)",
			s.Mapping.Name, clientConn.RemoteAddr(), fpPrefix(s.Password), fpPrefix(string(passwordBuf)))
		return
	}

	// Read CRLF
	crlf := make([]byte, 2)
	if _, err := io.ReadFull(clientConn, crlf); err != nil {
		return
	}
	if crlf[0] != 0x0D || crlf[1] != 0x0A {
		util.LogModuleDebug("trojan", "[%s] invalid CRLF in handshake: %02X %02X", s.Mapping.Name, crlf[0], crlf[1])
		return
	}

	// Read CMD + ATYP
	cmdAtyp := make([]byte, 2)
	if _, err := io.ReadFull(clientConn, cmdAtyp); err != nil {
		return
	}
	cmd := cmdAtyp[0] // 0x01=CONNECT, 0x02=BIND, 0x03=UDP_ASSOCIATE
	atyp := cmdAtyp[1]

	var dstAddr string
	switch atyp {
	case 0x01: // IPv4
		ipBuf := make([]byte, 4)
		if _, err := io.ReadFull(clientConn, ipBuf); err != nil {
			return
		}
		dstAddr = net.IP(ipBuf).String()
	case 0x03: // Domain
		lenBuf := make([]byte, 1)
		if _, err := io.ReadFull(clientConn, lenBuf); err != nil {
			return
		}
		domainBuf := make([]byte, lenBuf[0])
		if _, err := io.ReadFull(clientConn, domainBuf); err != nil {
			return
		}
		dstAddr = string(domainBuf)
	case 0x04: // IPv6
		ipBuf := make([]byte, 16)
		if _, err := io.ReadFull(clientConn, ipBuf); err != nil {
			return
		}
		dstAddr = net.IP(ipBuf).String()
	default:
		return
	}

	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(clientConn, portBuf); err != nil {
		return
	}
	dstPort := int(binary.BigEndian.Uint16(portBuf))

	// Read trailing CRLF
	if _, err := io.ReadFull(clientConn, crlf); err != nil {
		return
	}

	if cmd == 0x02 { // BIND -> reverse registration
		util.LogModuleInfo("trojan", "[%s] BIND received for %s:%d from %s", s.Mapping.Name, dstAddr, dstPort, clientConn.RemoteAddr())
		if dstPort == reverse.BindPortControl {
			// Control connection: PORT=1 means this is a control channel
			handleControlConnection(clientConn, dstAddr)
			shouldClose = false
			return
		}
		if dstPort == reverse.BindPortP2P {
			// P2P connection: PORT=2 means this is a P2P channel
			handleP2PConnection(clientConn, dstAddr, s.Password, false, s.Mapping.IsP2PIdentityOptional())
			shouldClose = false
			return
		}
		if dstPort != reverse.BindPortData {
			util.LogModuleInfo("trojan", "[%s] BIND rejected: invalid port %d (only 0, 1, or 2 allowed)", s.Mapping.Name, dstPort)
			return
		}
		// Data connection: PORT=0 only, goes to Registry
		if !db.HasReverseAddress(dstAddr) {
			// Fallback: check if this is a dynamically allocated address
			if GlobalControlManager == nil || !GlobalControlManager.IsDynamicAddress(dstAddr) {
				return // address not supported, close connection
			}
		}
		reverse.HandleReverseConnection(clientConn, dstAddr)
		shouldClose = false
		return
	}

	if cmd == 0x03 { // UDP ASSOCIATE
		s.handleUDPAssociate(clientConn)
		shouldClose = false
		return
	}

	connID := util.NextConnID()
	util.LogModuleInfo("trojan", "[%s] [%s] %s -> %s:%d mesh dial connecting", s.Mapping.Name, connID, clientConn.RemoteAddr(), dstAddr, dstPort)

	targetConn, cleanup, err := s.MeshDialWithModeB(dstAddr, dstPort, clientConn.RemoteAddr().String(), "Trojan")
	if err != nil {
		util.LogModuleInfo("trojan", "[%s] [%s] connect fail %s:%d: %v", s.Mapping.Name, connID, dstAddr, dstPort, err)
		return
	}
	defer targetConn.Close()
	defer cleanup()

	util.LogModuleInfo("trojan", "[%s] [%s] %s -> %s:%d via MESH", s.Mapping.Name, connID, clientConn.RemoteAddr(), dstAddr, dstPort)
	util.RelayWithRateLimit(clientConn, targetConn, nil, nil)
}

// handleUDPAssociate handles Trojan UDP ASSOCIATE requests.
func (s *TrojanServer) handleUDPAssociate(tlsConn net.Conn) {
	connID := util.NextConnID()
	udpLn, err := dialer.ListenUDP()
	if err != nil {
		util.LogModuleInfo("trojan", "[%s] [%s] UDP listen fail: %v", s.Mapping.Name, tlsConn.RemoteAddr(), err)
		return
	}
	defer udpLn.Close()

	proxyConns := make(map[string]*udpProxyConn)
	seenTargets := util.NewFIFOSet(maxSeenTargets)
	var proxyMu sync.Mutex
	var writeMu sync.Mutex
	closed := make(chan struct{})
	var closeOnce sync.Once

	udpPort := udpLn.LocalAddr().(*net.UDPAddr).Port
	util.LogModuleInfo("trojan", "[%s] [%s] UDP ASSOCIATE started (port %d)", s.Mapping.Name, tlsConn.RemoteAddr(), udpPort)
	rec := connlog.Start("Trojan:"+s.Mapping.Name, "UDP", tlsConn.RemoteAddr().String(), "")
	defer rec.Close()

	closeAll := func() {
		closeOnce.Do(func() {
			util.LogModuleInfo("trojan", "[%s] [%s] UDP ASSOCIATE closed (port %d)", s.Mapping.Name, tlsConn.RemoteAddr(), udpPort)
			close(closed)
			proxyMu.Lock()
			for _, upc := range proxyConns {
				upc.cancel()
				upc.pc.Close()
			}
			proxyConns = nil
			proxyMu.Unlock()
			udpLn.Close()
			tlsConn.Close()
		})
	}
	defer closeAll()

	// Goroutine: read UDP replies and write to TLS connection
	go func() {
		buf := make([]byte, 65535)
		for {
			select {
			case <-closed:
				return
			default:
			}

			udpLn.SetReadDeadline(time.Now().Add(60 * time.Second))
			n, srcAddr, err := udpLn.ReadFrom(buf)
			if err != nil {
				if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					continue
				}
				if util.IsClosedErr(err) {
					util.LogModuleDebug("trojan", "[%s] UDP reply read closed (normal): %v", s.Mapping.Name, err)
				} else {
					util.LogModuleWarn("trojan", "[%s] UDP reply read error: %v", s.Mapping.Name, err)
				}
				return
			}

			if seenTargets.Put(srcAddr.String()) {
				util.LogModuleInfo("trojan", "[%s] UDP <- %s", s.Mapping.Name, srcAddr.String())
			}

			atyp, addrBytes := util.EncodeTrojanAddrFromNetAddr(srcAddr)
			var pkt []byte
			pkt = append(pkt, atyp)
			pkt = append(pkt, addrBytes...)
			lengthBuf := make([]byte, 2)
			binary.BigEndian.PutUint16(lengthBuf, uint16(n))
			pkt = append(pkt, lengthBuf...)
			pkt = append(pkt, 0x0D, 0x0A)
			pkt = append(pkt, buf[:n]...)

			writeMu.Lock()
			_, err = tlsConn.Write(pkt)
			writeMu.Unlock()
			if err != nil {
				if util.IsClosedErr(err) {
					util.LogModuleDebug("trojan", "[%s] UDP reply write closed (normal): %v", s.Mapping.Name, err)
				} else {
					util.LogModuleWarn("trojan", "[%s] UDP reply write (target->client) error: %v", s.Mapping.Name, err)
				}
				return
			}
		}
	}()

	// Main loop: read from TLS connection and forward UDP packets
	for {
		select {
		case <-closed:
			return
		default:
		}

		tlsConn.SetReadDeadline(time.Now().Add(60 * time.Second))
		atyp, err := util.ReadByte(tlsConn)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				// Idle association: the client decides its own lifetime
				// (same as the UDP reply reads below and socks5's drain
				// loop). A dead client is reaped by TCP keepalive.
				continue
			}
			return
		}

		var dstAddr string
		var dstPort int
		switch atyp {
		case 0x01: // IPv4
			ipBuf := make([]byte, 4)
			if _, err := io.ReadFull(tlsConn, ipBuf); err != nil {
				return
			}
			dstAddr = net.IP(ipBuf).String()
			dstPort, err = util.ReadPort(tlsConn)
		case 0x03: // Domain
			lenBuf := make([]byte, 1)
			if _, err := io.ReadFull(tlsConn, lenBuf); err != nil {
				return
			}
			domainBuf := make([]byte, lenBuf[0])
			if _, err := io.ReadFull(tlsConn, domainBuf); err != nil {
				return
			}
			dstAddr = string(domainBuf)
			dstPort, err = util.ReadPort(tlsConn)
		case 0x04: // IPv6
			ipBuf := make([]byte, 16)
			if _, err := io.ReadFull(tlsConn, ipBuf); err != nil {
				return
			}
			dstAddr = net.IP(ipBuf).String()
			dstPort, err = util.ReadPort(tlsConn)
		default:
			return
		}
		if err != nil {
			return
		}

		length, err := util.ReadLength(tlsConn)
		if err != nil {
			return
		}

		crlf := make([]byte, 2)
		if _, err := io.ReadFull(tlsConn, crlf); err != nil {
			return
		}
		if crlf[0] != 0x0D || crlf[1] != 0x0A {
			util.LogModuleDebug("trojan", "[%s] invalid CRLF: %02X %02X", s.Mapping.Name, crlf[0], crlf[1])
			return
		}

		payload := make([]byte, length)
		if _, err := io.ReadFull(tlsConn, payload); err != nil {
			return
		}

		req, proxy, matchResult, err := db.ResolveMatch(config.NewConnectRequest("udp", dstAddr, dstPort), s.Mapping.Name)
		if err != nil {
			util.LogModuleWarn("trojan", "[%s] UDP resolve match failed: %v", s.Mapping.Name, err)
			continue
		}
		if proxy == nil || strings.ToUpper(proxy.Type) == config.ProxyREJECT {
			continue
		}
		// Session-level record: idempotent, so the first resolved target wins.
		rec.Resolve(req.DstAddr, req.DstPort, matchResult).Establish(connID, proxy, proxy.IsDirect())

		targetKey := fmt.Sprintf("%s:%d", req.DstAddr, req.DstPort)
		if seenTargets.Put(targetKey) {
			util.LogModuleInfo("trojan", "[%s] UDP -> %s:%d via %s(%s)", s.Mapping.Name, req.DstAddr, req.DstPort, proxy.Name, proxy.Type)
		}

		targetAddr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(req.DstAddr, strconv.Itoa(req.DstPort)))
		if err != nil {
			continue
		}

		if strings.ToUpper(proxy.Type) == config.ProxyDIRECT {
			if _, err := udpLn.WriteTo(payload, targetAddr); err != nil {
				if util.IsClosedErr(err) {
					util.LogModuleDebug("trojan", "[%s] UDP direct write closed for %s:%d: %v", s.Mapping.Name, dstAddr, dstPort, err)
				} else {
					util.LogModuleWarn("trojan", "[%s] UDP direct write fail for %s:%d: %v", s.Mapping.Name, dstAddr, dstPort, err)
				}
			}
		} else {
			var startGoroutine func()
			proxyMu.Lock()
			upc, ok := proxyConns[proxy.Name]
			if !ok {
				pc, err := dialer.NewUDPDialer(proxy).DialPacket()
				if err != nil {
					proxyMu.Unlock()
					util.LogModuleInfo("trojan", "[%s] UDP proxy conn fail for %s:%d via %s: %v", s.Mapping.Name, dstAddr, dstPort, proxy.Name, err)
					continue
				}
				ctx, cancel := context.WithCancel(context.Background())
				upc = &udpProxyConn{pc: pc, cancel: cancel}
				proxyConns[proxy.Name] = upc

				// Defer goroutine start until after lock is released
				startGoroutine = func() {
					go func(pc net.PacketConn) {
						defer func() {
							proxyMu.Lock()
							if upc2, ok := proxyConns[proxy.Name]; ok && upc2.pc == pc {
								atomic.StoreInt32(&upc2.dead, 1)
								delete(proxyConns, proxy.Name)
							}
							proxyMu.Unlock()
						}()
						buf := make([]byte, 65535)
						for {
							select {
							case <-ctx.Done():
								return
							case <-closed:
								return
							default:
							}

							pc.SetReadDeadline(time.Now().Add(60 * time.Second))
							n, srcAddr, err := pc.ReadFrom(buf)
							if err != nil {
								if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
									continue
								}
								return
							}

							if seenTargets.Put(srcAddr.String()) {
								if util.IsClosedErr(err) {
									util.LogModuleDebug("trojan", "[%s] UDP proxy read closed (normal): %v", s.Mapping.Name, err)
								} else {
									util.LogModuleWarn("trojan", "[%s] UDP proxy read error: %v", s.Mapping.Name, err)
								}
								return
							}

							if seenTargets.Put(srcAddr.String()) {
								util.LogModuleInfo("trojan", "[%s] UDP <- %s via %s", s.Mapping.Name, srcAddr.String(), proxy.Name)
							}

							atyp, addrBytes := util.EncodeTrojanAddrFromNetAddr(srcAddr)
							var pkt []byte
							pkt = append(pkt, atyp)
							pkt = append(pkt, addrBytes...)
							lengthBuf := make([]byte, 2)
							binary.BigEndian.PutUint16(lengthBuf, uint16(n))
							pkt = append(pkt, lengthBuf...)
							pkt = append(pkt, 0x0D, 0x0A)
							pkt = append(pkt, buf[:n]...)

							writeMu.Lock()
							_, err = tlsConn.Write(pkt)
							writeMu.Unlock()
							if err != nil {
								if util.IsClosedErr(err) {
									util.LogModuleDebug("trojan", "[%s] UDP proxy write closed (normal): %v", s.Mapping.Name, err)
								} else {
									util.LogModuleWarn("trojan", "[%s] UDP proxy write error: %v", s.Mapping.Name, err)
								}
								return
							}
						}
					}(pc)
				}
			}
			proxyMu.Unlock()

			if startGoroutine != nil {
				startGoroutine()
			}

			if _, err := upc.pc.WriteTo(payload, targetAddr); err != nil {
				if util.IsClosedErr(err) {
					util.LogModuleDebug("trojan", "[%s] UDP write closed for %s:%d via %s: %v", s.Mapping.Name, dstAddr, dstPort, proxy.Name, err)
				} else {
					util.LogModuleWarn("trojan", "[%s] UDP write fail for %s:%d via %s: %v", s.Mapping.Name, dstAddr, dstPort, proxy.Name, err)
				}
			}
		}
	}
}

// fpPrefix returns a short, non-reversible-looking prefix for log messages.
func fpPrefix(s string) string {
	const n = 8
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func StartTrojan(mapping *config.Mapping) (net.Listener, error) {
	srv := &TrojanServer{
		BaseServer: BaseServer{Mapping: mapping},
		Password:   util.Sha224Hex(mapping.Password),
	}
	return startTLS(mapping.ListenAddr, mapping.Port, srv)
}

// normalizeSNI canonicalizes a TLS server name for routing. SNI is
// case-insensitive and a trailing root dot is insignificant; config and
// client hello must be normalized before comparison.
func normalizeSNI(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimSuffix(s, ".")
	return strings.ToLower(s)
}

// StartTrojanSNI starts a Trojan server with SNI-based routing for multiple mappings on the same port
func StartTrojanSNI(mappings []*config.Mapping, port int) (net.Listener, error) {
	// Build SNI -> mapping/cert maps. Only a mapping with an empty Sni acts as
	// the fallback for unmatched SNIs; non-empty SNI mappings must match.
	// Without such a default the connection is rejected rather than silently
	// routed to another mapping's password.
	sniCerts := make(map[string]*tls.Certificate)
	sniMappings := make(map[string]*config.Mapping)
	var defaultCert *tls.Certificate
	var defaultMapping *config.Mapping

	// All self-hosted listeners share the node identity certificate so there is
	// one CA (mesh CA) behind every locally served TLS endpoint. The identity
	// cert has no SAN yet, so clients still dial with skip-cert-verify; node
	// authenticity is enforced by the inner P2P mTLS.
	identityCert, hasIdentity := localTLSCert()
	if !hasIdentity {
		util.LogModuleWarn("trojan", "identity/ not deployed; trojan SNI listener on :%d falls back to ephemeral self-signed certs", port)
	}

	for _, m := range mappings {
		cert := &identityCert
		if !hasIdentity {
			generated, err := util.GenerateSelfSignedCertForHosts(m.Sni)
			if err != nil {
				return nil, fmt.Errorf("trojan-sni: generate cert fail: %w", err)
			}
			cert = &generated
		}
		if key := normalizeSNI(m.Sni); key != "" {
			if prev, dup := sniMappings[key]; dup {
				util.LogModuleWarn("trojan", "duplicate SNI %q on port %d: mapping %q overrides %q", key, port, m.Name, prev.Name)
			}
			sniCerts[key] = cert
			sniMappings[key] = m
		} else {
			defaultCert = cert
			defaultMapping = m
		}
	}

	tlsConf := &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			sni := normalizeSNI(hello.ServerName)
			cert, ok := sniCerts[sni]
			if !ok {
				cert = defaultCert
			}
			if cert == nil {
				util.LogModuleWarn("trojan", "reject unknown SNI=%q from %s (no default mapping)", hello.ServerName, hello.Conn.RemoteAddr())
				return nil, fmt.Errorf("no cert for SNI: %q", hello.ServerName)
			}
			return &tls.Config{
				MinVersion:   tls.VersionTLS12,
				Certificates: []tls.Certificate{*cert},
			}, nil
		},
	}

	addr := fmt.Sprintf(":%d", port)
	ln, err := tls.Listen("tcp", addr, tlsConf)
	if err != nil {
		return nil, err
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				util.LogModuleInfo("trojan", "accept error: %v", err)
				return
			}
			go func(c net.Conn) {
				tlsConn, ok := c.(*tls.Conn)
				if !ok {
					c.Close()
					return
				}

				// tls.Listen's Accept does NOT complete the handshake.
				// Handshake is deferred until first Read/Write.
				// We must explicitly complete it here so that
				// ConnectionState().ServerName is populated.
				if err := tlsConn.Handshake(); err != nil {
					util.LogModuleInfo("trojan", "handshake error from %s: %v", c.RemoteAddr(), err)
					c.Close()
					return
				}
				// Keepalive 30s probes: a silently-dead client leg
				// (NAT expiry, mobile radio drop) is reaped by RST in
				// minutes instead of the OS-default ~2h black hole.
				configureTCPConn(tlsConn)

				sni := normalizeSNI(tlsConn.ConnectionState().ServerName)
				m, ok := sniMappings[sni]
				if !ok {
					m = defaultMapping
				}
				if m == nil {
					util.LogModuleInfo("trojan", "no mapping for SNI=%q from %s", sni, c.RemoteAddr())
					c.Close()
					return
				}

				util.LogModuleInfo("trojan", "SNI=%q mapped to %s for %s", sni, m.Name, c.RemoteAddr())
				srv := &TrojanServer{
					BaseServer: BaseServer{Mapping: m},
					Password:   util.Sha224Hex(m.Password),
				}
				srv.HandleConn(c)
				// HandleConn manages connection lifecycle:
				// - CONNECT: closes clientConn after relay completes
				// - BIND: delegates to reverse.HandleReverseConnection, which manages the connection
			}(conn)
		}
	}()

	return ln, nil
}
