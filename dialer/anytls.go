package dialer

import (
	"context"
	"crypto/sha256"
	cryptotls "crypto/tls"
	"encoding/binary"
	"fmt"
	"net"
	"time"

	"anytls/proxy/padding"
	"anytls/proxy/session"
	utls "github.com/refraction-networking/utls"
	M "github.com/sagernet/sing/common/metadata"
	uot "github.com/sagernet/sing/common/uot"

	"phaethon/util"
)

// AnyTLSDialer connects through an AnyTLS server (TLS-based multiplexed proxy).
// Each Dial opens one outer TLS session with a single stream; session reuse is
// disabled so a closed stream releases its session immediately.
type AnyTLSDialer struct {
	BaseDialer
}

func (d *AnyTLSDialer) Dial(dstAddr string, dstPort int) (net.Conn, error) {
	return d.DialContext(context.Background(), dstAddr, dstPort)
}

func (d *AnyTLSDialer) DialContext(ctx context.Context, dstAddr string, dstPort int) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	client := d.newSession(ctx)
	stream, err := client.CreateStream(ctx)
	if err != nil {
		return nil, fmt.Errorf("anytls: create stream fail: %w", err)
	}
	if err := writeSocksAddr(stream, dstAddr, dstPort); err != nil {
		stream.Close()
		return nil, fmt.Errorf("anytls: write destination fail: %w", err)
	}
	util.LogModuleDebug("anytls", "Connecting %s via %s:%d", dstAddr, d.Proxy.Server, d.Proxy.Port)
	return stream, nil
}

// DialPacket opens one session stream addressed to the UoT magic destination and
// speaks sing-box UoT on it. The AnyTLS reference server maps that destination
// to UDP-over-TCP, so this is the protocol's standard UDP path.
func (d *AnyTLSDialer) DialPacket() (net.PacketConn, error) {
	sessionCtx := context.Background()
	client := d.newSession(sessionCtx)
	dialCtx, cancel := context.WithTimeout(sessionCtx, 30*time.Second)
	defer cancel()
	stream, err := client.CreateStream(dialCtx)
	if err != nil {
		return nil, fmt.Errorf("anytls-udp: create stream fail: %w", err)
	}
	if err := writeSocksAddr(stream, uot.MagicAddress, 0); err != nil {
		stream.Close()
		return nil, fmt.Errorf("anytls-udp: write magic destination fail: %w", err)
	}
	// Destination is ignored by the server when IsConnect is false (every packet
	// carries its own address); it only has to be a encodable placeholder.
	req := uot.Request{IsConnect: false, Destination: M.Socksaddr{Fqdn: "uot.invalid"}}
	if err := uot.WriteRequest(stream, req); err != nil {
		stream.Close()
		return nil, fmt.Errorf("anytls-udp: write uot request fail: %w", err)
	}
	util.LogModuleDebug("anytls", "UDP (UoT) via %s:%d", d.Proxy.Server, d.Proxy.Port)
	return uot.NewConn(stream, req), nil
}

// newSession builds the outer TLS session client. The session dies with ctx.
func (d *AnyTLSDialer) newSession(ctx context.Context) *session.Client {
	sni := d.Proxy.Sni
	if sni == "" {
		sni = d.Proxy.Servername
	}
	if sni == "" {
		sni = d.Proxy.Server
	}

	dialOut := func(dctx context.Context) (net.Conn, error) {
		raw, cleanup, err := dialHandshakeConn(dctx, d.Proxy)
		if err != nil {
			return nil, fmt.Errorf("anytls: connect to server %s:%d fail: %w", d.Proxy.Server, d.Proxy.Port, err)
		}
		defer cleanup()
		protos := anytlsALPN(d.Proxy.ALPN)
		if fp := d.Proxy.Fingerprint; fp != "" {
			// Use the preset directly: rebuilding it via UTLSIdToSpec/ApplyPreset
			// reorders extensions and changes JA3/JA4, which anti-censorship
			// frontends reject even though the key share and SNI are correct.
			uConn := utls.UClient(raw, &utls.Config{
				ServerName:         sni,
				InsecureSkipVerify: d.Proxy.SkipCertVerify,
				NextProtos:         protos,
			}, *fingerprintToUTLS(fp))
			if err := uConn.Handshake(); err != nil {
				raw.Close()
				return nil, fmt.Errorf("anytls: uTLS handshake fail: %w", err)
			}
			util.SetTCPNoDelay(uConn)
			return uConn, nil
		}
		tlsConn := cryptotls.Client(raw, &cryptotls.Config{
			ServerName:         sni,
			InsecureSkipVerify: d.Proxy.SkipCertVerify,
			NextProtos:         protos,
		})
		if err := tlsConn.HandshakeContext(dctx); err != nil {
			raw.Close()
			return nil, fmt.Errorf("anytls: TLS handshake fail: %w", err)
		}
		util.SetTCPNoDelay(tlsConn)
		return tlsConn, nil
	}

	return session.NewClient(ctx, func(dctx context.Context) (net.Conn, error) {
		conn, err := dialOut(dctx)
		if err != nil {
			return nil, err
		}
		if err := writeAnyTLSAuth(conn, d.Proxy.Password); err != nil {
			conn.Close()
			return nil, fmt.Errorf("anytls: write auth: %w", err)
		}
		return conn, nil
	}, &padding.DefaultPaddingFactory,
		30*time.Second, 30*time.Second, 0, true)
}

// anytlsALPN mirrors Chrome's default offer. The subscription usually only
// lists h2, but real Chrome (and Clash) also include http/1.1; servers behind a
// JA3/JA4 allowlist can reject a hello that offers h2 alone.
func anytlsALPN(given []string) []string {
	out := make([]string, 0, len(given)+1)
	hasHTTP1 := false
	for _, p := range given {
		if p == "" {
			continue
		}
		out = append(out, p)
		if p == "http/1.1" {
			hasHTTP1 = true
		}
	}
	if len(out) == 0 {
		return []string{"h2", "http/1.1"}
	}
	if !hasHTTP1 {
		out = append(out, "http/1.1")
	}
	return out
}

// writeAnyTLSAuth sends the AnyTLS session preamble expected by the server:
// SHA256(password) | paddingLen(2) | zero padding. The reference client sends
// this on every new outer connection before any session frame.
func writeAnyTLSAuth(w net.Conn, password string) error {
	sum := sha256.Sum256([]byte(password))
	paddingLen := 0
	if f := padding.DefaultPaddingFactory.Load(); f != nil {
		if sizes := f.GenerateRecordPayloadSizes(0); len(sizes) > 0 {
			paddingLen = sizes[0]
		}
	}
	buf := make([]byte, 0, len(sum)+2+paddingLen)
	buf = append(buf, sum[:]...)
	var p [2]byte
	binary.BigEndian.PutUint16(p[:], uint16(paddingLen))
	buf = append(buf, p[:]...)
	buf = append(buf, make([]byte, paddingLen)...)
	_, err := w.Write(buf)
	return err
}

// writeSocksAddr writes a SOCKS5-style destination address, which is the
// AnyTLS stream preamble.
func writeSocksAddr(w net.Conn, host string, port int) error {
	ip := net.ParseIP(host)
	buf := make([]byte, 0, 1+1+255+2)
	if ip4 := ip.To4(); ip4 != nil {
		buf = append(buf, 0x01)
		buf = append(buf, ip4...)
	} else if ip6 := ip.To16(); ip6 != nil {
		buf = append(buf, 0x04)
		buf = append(buf, ip6...)
	} else {
		if len(host) > 255 {
			return fmt.Errorf("host too long")
		}
		buf = append(buf, 0x03, byte(len(host)))
		buf = append(buf, host...)
	}
	var p [2]byte
	binary.BigEndian.PutUint16(p[:], uint16(port))
	buf = append(buf, p[:]...)
	_, err := w.Write(buf)
	return err
}
