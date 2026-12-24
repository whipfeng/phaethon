package dialer

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	cryptotls "crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/google/uuid"
	utls "github.com/refraction-networking/utls"
	"golang.org/x/crypto/hkdf"

	"phaethon/util"
)

const (
	vlessVersion    = byte(0)
	vlessFlowXRV    = "xtls-rprx-vision"
	vlessFlowXRVUDP = "xtls-rprx-vision-udp443"
	vlessCommandTCP = byte(0x01)
	vlessCommandUDP = byte(0x02)
	// VLESS address types (xray-core common/protocol): IPv4=1, Domain=2, IPv6=3.
	// These are NOT the SOCKS5 values (domain=3, IPv6=4).
	vlessAddrTypeIPv4   = byte(0x01)
	vlessAddrTypeDomain = byte(0x02)
	vlessAddrTypeIPv6   = byte(0x03)
)

// VLESSDialer connects through a VLESS proxy.
// This is a self-contained implementation derived from xray-core VLESS outbound.
// It currently supports VLESS v0 over TLS (flow=""), and the XTLS Vision flow
// via utls fingerprinting. REALITY support is preserved using xray-core's
// transport/internet/reality package, which keeps a transitive xray-core
// dependency until we re-implement REALITY on top of github.com/xtls/reality
// directly.
type VLESSDialer struct {
	BaseDialer
}

func (d *VLESSDialer) Dial(dstAddr string, dstPort int) (net.Conn, error) {
	return d.dialWithCommand(nil, dstAddr, dstPort, vlessCommandTCP)
}

// DialContext is Dial with cancellation support: ctx is propagated to the next
// hop and bounds the TLS + VLESS handshake.
func (d *VLESSDialer) DialContext(ctx context.Context, dstAddr string, dstPort int) (net.Conn, error) {
	return d.dialWithCommand(ctx, dstAddr, dstPort, vlessCommandTCP)
}

func (d *VLESSDialer) DialPacket() (net.PacketConn, error) {
	conn, err := d.dialWithCommand(nil, "0.0.0.0", 0, vlessCommandUDP)
	if err != nil {
		return nil, err
	}
	if pc, ok := conn.(net.PacketConn); ok {
		return pc, nil
	}
	return &vlessPacketConn{Conn: conn}, nil
}

func (d *VLESSDialer) dialWithCommand(ctx context.Context, dstAddr string, dstPort int, cmd byte) (net.Conn, error) {
	if ctx == nil {
		// Dial()/DialPacket() have no caller context; REALITY's uTLS handshake
		// calls context.WithCancel and panics on a nil parent.
		ctx = context.Background()
	}
	// Resolve target address / port
	host, port := dstAddr, dstPort
	if h, po, err := net.SplitHostPort(dstAddr); err == nil {
		host = h
		if pi, err := strconv.Atoi(po); err == nil {
			port = pi
		}
	}

	// Establish transport to the VLESS server.
	conn, err := d.dialTransport(ctx)
	if err != nil {
		return nil, err
	}

	// Write VLESS request header.
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := d.writeRequestHeader(conn, cmd, host, port); err != nil {
		conn.Close()
		return nil, fmt.Errorf("vless: write request header fail: %w", err)
	}
	conn.SetDeadline(time.Time{})

	// The response header is read lazily on the first Read. xray servers keep
	// it buffered until target data flows, and XTLS Vision servers only start
	// forwarding once the client sends its first payload (usually the inner TLS
	// ClientHello). Reading it here would deadlock for Vision nodes.
	util.LogModuleDebug("vless", "Connecting %s:%d via %s:%d", d.Proxy.Name, d.ConnIDStr(), dstAddr, dstPort, d.Proxy.Server, d.Proxy.Port)
	vc := &vlessConn{Conn: conn}
	if strings.HasPrefix(d.Proxy.Flow, "xtls-rprx-vision") {
		uuid, err := parseVlessUUID(d.Proxy.UUID)
		if err == nil {
			v := &visionConn{Conn: vc, uuid: uuid}
			// XTLS splice: when the server switches to direct copy it writes
			// plaintext to the raw TCP socket, bypassing the outer TLS layer.
			switch cc := conn.(type) {
			case *utls.UConn:
				v.raw = cc.NetConn()
				v.takeLeft = func() []byte { return takeTLSLeftovers(cc.Conn) }
			case *cryptotls.Conn:
				v.raw = cc.NetConn()
				v.takeLeft = func() []byte { return takeTLSLeftovers(cc) }
			}
			return v, nil
		}
	}
	return vc, nil
}

// dialTransport opens the stream to the VLESS server and applies the
// configured carrier (plain TCP when security=none, optional WebSocket).
func (d *VLESSDialer) dialTransport(ctx context.Context) (net.Conn, error) {
	sec := strings.ToLower(d.Proxy.Cipher)
	var conn net.Conn
	var err error
	if sec == "none" {
		var cleanup func()
		conn, cleanup, err = dialHandshakeConn(ctx, d.Proxy.Next, d.Proxy.Server, d.Proxy.Port)
		if err != nil {
			return nil, fmt.Errorf("vless: connect to server %s:%d fail: %w", d.Proxy.Server, d.Proxy.Port, err)
		}
		defer cleanup()
		util.SetTCPNoDelay(conn)
	} else {
		conn, err = d.dialTLS(ctx)
	}
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(d.Proxy.Transport, "ws") {
		host := d.Proxy.WSHost
		if host == "" {
			host = d.sni()
		}
		ws, werr := dialWSClient(ctx, conn, host, d.Proxy.WSPath)
		if werr != nil {
			conn.Close()
			return nil, werr
		}
		return ws, nil
	}
	return conn, nil
}

func (d *VLESSDialer) dialTLS(ctx context.Context) (net.Conn, error) {
	rawConn, cleanup, err := dialHandshakeConn(ctx, d.Proxy.Next, d.Proxy.Server, d.Proxy.Port)
	if err != nil {
		return nil, fmt.Errorf("vless: connect to server %s:%d fail: %w", d.Proxy.Server, d.Proxy.Port, err)
	}
	defer cleanup()

	if strings.EqualFold(d.Proxy.Cipher, "reality") {
		return d.dialRealityTLS(ctx, rawConn)
	}

	sni := d.sni()
	tlsConf := &cryptotls.Config{
		InsecureSkipVerify: d.Proxy.SkipCertVerify,
		ServerName:         sni,
	}
	var nextProtos []string
	if strings.EqualFold(d.Proxy.Transport, "ws") {
		// WebSocket runs over HTTP/1.1; prevent ALPN from selecting h2.
		nextProtos = []string{"http/1.1"}
		tlsConf.NextProtos = nextProtos
	}

	fp := d.Proxy.Fingerprint
	rawConn.SetDeadline(time.Now().Add(15 * time.Second))
	if fp != "" && strings.EqualFold(d.Proxy.Transport, "ws") {
		// Keep the requested fingerprint but pin ALPN to http/1.1 so the origin
		// does not see an HTTP/2 ClientHello it will reject.
		if id := fingerprintToUTLS(fp); id != nil {
			if spec, serr := utls.UTLSIdToSpec(*id); serr == nil {
				for i := range spec.Extensions {
					if alpn, ok := spec.Extensions[i].(*utls.ALPNExtension); ok {
						alpn.AlpnProtocols = []string{"http/1.1"}
					}
				}
				uConn := utls.UClient(rawConn, &utls.Config{
					InsecureSkipVerify: d.Proxy.SkipCertVerify,
					ServerName:         sni,
					NextProtos:         []string{"http/1.1"},
				}, utls.HelloCustom)
				if err := uConn.ApplyPreset(&spec); err == nil {
					if err := uConn.Handshake(); err != nil {
						rawConn.Close()
						return nil, fmt.Errorf("vless: utls ws handshake fail: %w", err)
					}
					uConn.SetDeadline(time.Time{})
					util.SetTCPNoDelay(uConn)
					return uConn, nil
				}
			}
		}
	}
	if fp != "" && !strings.EqualFold(d.Proxy.Transport, "ws") {
		id := fingerprintToUTLS(fp)
		uConn := utls.UClient(rawConn, &utls.Config{
			InsecureSkipVerify: d.Proxy.SkipCertVerify,
			ServerName:         sni,
			NextProtos:         nextProtos,
		}, *id)
		if err := uConn.Handshake(); err != nil {
			rawConn.Close()
			return nil, fmt.Errorf("vless: utls handshake fail: %w", err)
		}
		uConn.SetDeadline(time.Time{})
		util.SetTCPNoDelay(uConn)
		return uConn, nil
	}

	tlsConn := cryptotls.Client(rawConn, tlsConf)
	if err := tlsConn.Handshake(); err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("vless: TLS handshake fail: %w", err)
	}
	tlsConn.SetDeadline(time.Time{})
	util.SetTCPNoDelay(tlsConn)
	return tlsConn, nil
}

func (d *VLESSDialer) sni() string {
	sni := d.Proxy.Sni
	if sni == "" {
		sni = d.Proxy.Servername
	}
	if sni == "" {
		sni = d.Proxy.Server
	}
	return sni
}

// REALITY client version advertised in the ClientHello session ID. Servers may
// enforce a min/max client version; 25.10.15 mirrors xray-core v25.10.15.
const (
	realityVersionX = byte(25)
	realityVersionY = byte(10)
	realityVersionZ = byte(15)
)

// dialRealityTLS performs the REALITY handshake on top of a raw TCP connection.
// REALITY reuses a uTLS ClientHello: the X25519 (or ML-KEM) key share is used to
// derive an auth key from the server public key, and the session ID is sealed
// with AES-GCM over the ClientHello. A genuine REALITY server answers with a
// certificate whose signature is an HMAC of its ephemeral public key; anything
// else (the fallback site) fails verification.
func (d *VLESSDialer) dialRealityTLS(ctx context.Context, rawConn net.Conn) (net.Conn, error) {
	publicKey, shortID, err := d.realityParams()
	if err != nil {
		return nil, err
	}
	serverName := d.sni()
	fp := d.Proxy.Fingerprint
	if fp == "" {
		fp = "chrome"
	}

	var authKey []byte
	verified := false
	uConfig := &utls.Config{
		ServerName:             serverName,
		InsecureSkipVerify:     true,
		SessionTicketsDisabled: true,
	}
	uConfig.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return fmt.Errorf("REALITY: empty certificate")
		}
		leaf, perr := x509.ParseCertificate(rawCerts[0])
		if perr != nil {
			return fmt.Errorf("REALITY: parse certificate: %w", perr)
		}
		if pub, ok := leaf.PublicKey.(ed25519.PublicKey); ok {
			h := hmac.New(sha512.New, authKey)
			h.Write(pub)
			if hmac.Equal(h.Sum(nil), leaf.Signature) {
				verified = true
				return nil
			}
		}
		// Fallback verification against the disguise site's real chain. A genuine
		// REALITY server never reaches this path, so success here means we spoke
		// to the decoy and must not proceed.
		opts := x509.VerifyOptions{DNSName: serverName, Intermediates: x509.NewCertPool()}
		for _, c := range rawCerts[1:] {
			if ic, ierr := x509.ParseCertificate(c); ierr == nil {
				opts.Intermediates.AddCert(ic)
			}
		}
		if _, verr := leaf.Verify(opts); verr != nil {
			return verr
		}
		return nil
	}

	uConn := utls.UClient(rawConn, uConfig, *fingerprintToUTLS(fp))
	if err := uConn.BuildHandshakeState(); err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("vless: REALITY build handshake state: %w", err)
	}
	hello := uConn.HandshakeState.Hello
	if len(hello.Raw) < 39+32 {
		rawConn.Close()
		return nil, fmt.Errorf("vless: REALITY unexpected ClientHello length %d", len(hello.Raw))
	}
	hello.SessionId = make([]byte, 32)
	copy(hello.Raw[39:], hello.SessionId)
	hello.SessionId[0] = realityVersionX
	hello.SessionId[1] = realityVersionY
	hello.SessionId[2] = realityVersionZ
	hello.SessionId[3] = 0
	binary.BigEndian.PutUint32(hello.SessionId[4:], uint32(time.Now().Unix()))
	copy(hello.SessionId[8:], shortID[:])

	state13 := uConn.HandshakeState.State13
	var ecdhe *ecdh.PrivateKey
	if state13.KeyShareKeys != nil {
		ecdhe = state13.KeyShareKeys.Ecdhe
		if ecdhe == nil {
			ecdhe = state13.KeyShareKeys.MlkemEcdhe
		}
	}
	if ecdhe == nil {
		rawConn.Close()
		return nil, fmt.Errorf("vless: REALITY fingerprint %q does not offer a TLS 1.3 key share", fp)
	}
	sharedSecret, err := ecdhe.ECDH(publicKey)
	if err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("vless: REALITY ECDH: %w", err)
	}
	authKey = make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, sharedSecret, hello.Random[:20], []byte("REALITY")), authKey); err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("vless: REALITY derive key: %w", err)
	}
	block, err := aes.NewCipher(authKey)
	if err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("vless: REALITY cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("vless: REALITY GCM: %w", err)
	}
	aead.Seal(hello.SessionId[:0], hello.Random[20:], hello.SessionId[:16], hello.Raw)
	copy(hello.Raw[39:], hello.SessionId)

	rawConn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := uConn.HandshakeContext(ctx); err != nil {
		rawConn.Close()
		return nil, fmt.Errorf("vless: REALITY handshake fail: %w", err)
	}
	if !verified {
		uConn.Close()
		return nil, fmt.Errorf("vless: REALITY handshake not authenticated (server is not the REALITY target)")
	}
	uConn.SetDeadline(time.Time{})
	util.SetTCPNoDelay(uConn)
	return uConn, nil
}

// realityParams decodes the REALITY public key and short ID from the proxy's
// reality-opts map (Clash/Mihomo spellings) or the subscription pbk/sid fields.
func (d *VLESSDialer) realityParams() (*ecdh.PublicKey, [8]byte, error) {
	var shortID [8]byte
	opts := d.Proxy.RealityOpts
	rawPub := firstNonEmpty(opts, "public-key", "publicKey", "pbk")
	if rawPub == "" {
		return nil, shortID, fmt.Errorf("vless: REALITY public key missing")
	}
	rawPub = strings.TrimSpace(rawPub)
	decoders := []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.StdEncoding}
	var pubBytes []byte
	var lastErr error
	for _, enc := range decoders {
		b, derr := enc.DecodeString(rawPub)
		if derr == nil && len(b) == 32 {
			pubBytes = b
			lastErr = nil
			break
		}
		if derr != nil {
			lastErr = derr
		}
	}
	if len(pubBytes) != 32 {
		if lastErr == nil {
			lastErr = fmt.Errorf("decoded %d bytes, want 32", len(pubBytes))
		}
		return nil, shortID, fmt.Errorf("vless: REALITY public key invalid: %w", lastErr)
	}
	publicKey, err := ecdh.X25519().NewPublicKey(pubBytes)
	if err != nil {
		return nil, shortID, fmt.Errorf("vless: REALITY public key invalid: %w", err)
	}

	rawSID := strings.TrimSpace(firstNonEmpty(opts, "short-id", "shortId", "sid"))
	if rawSID != "" {
		sidBytes, derr := hex.DecodeString(rawSID)
		if derr != nil {
			return nil, shortID, fmt.Errorf("vless: REALITY short id invalid: %w", derr)
		}
		if len(sidBytes) > 8 {
			return nil, shortID, fmt.Errorf("vless: REALITY short id too long (%d bytes)", len(sidBytes))
		}
		copy(shortID[:], sidBytes)
	}
	return publicKey, shortID, nil
}

func firstNonEmpty(m map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := m[k]; v != "" {
			return v
		}
	}
	return ""
}

func (d *VLESSDialer) writeRequestHeader(w io.Writer, cmd byte, dstAddr string, dstPort int) error {
	uid, err := parseVlessUUID(d.Proxy.UUID)
	if err != nil {
		uid, err = parseVlessUUID(d.Proxy.Password)
		if err != nil {
			return fmt.Errorf("invalid vless uuid: %w", err)
		}
	}

	buf := make([]byte, 0, 512)
	buf = append(buf, vlessVersion)
	buf = append(buf, uid[:]...)

	// Addons: only flow is supported for now.
	flow := d.Proxy.Flow
	if flow != "" {
		// Normalize xtls-rprx-vision-udp443 to xtls-rprx-vision for header encoding.
		if flow == vlessFlowXRVUDP {
			flow = vlessFlowXRV
		}
		addons, err := marshalAddons(&vlessAddons{Flow: flow})
		if err != nil {
			return fmt.Errorf("marshal addons: %w", err)
		}
		buf = append(buf, byte(len(addons)))
		buf = append(buf, addons...)
	} else {
		buf = append(buf, 0)
	}

	buf = append(buf, cmd)

	// VLESS wire order: Command, Port (2), AddressType, Address.
	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], uint16(dstPort))
	buf = append(buf, portBuf[:]...)

	atyp, addrBytes, err := encodeVlessAddr(dstAddr, dstPort)
	if err != nil {
		return err
	}
	buf = append(buf, atyp)
	buf = append(buf, addrBytes...)

	if _, err := w.Write(buf); err != nil {
		return err
	}
	return nil
}

func (d *VLESSDialer) readResponseHeader(r io.Reader) error {
	return readVlessResponseHeader(r)
}

func readVlessResponseHeader(r io.Reader) error {
	resp := make([]byte, 2)
	if _, err := io.ReadFull(r, resp); err != nil {
		return err
	}
	if resp[0] != vlessVersion {
		return fmt.Errorf("unexpected version %d", resp[0])
	}
	length := resp[1]
	if length > 0 {
		addons := make([]byte, length)
		if _, err := io.ReadFull(r, addons); err != nil {
			return err
		}
		// We don't need to parse server addons for normal forwarding.
	}
	return nil
}

// vlessConn defers the VLESS response-header read until the first Read so the
// caller can send its first payload (inner TLS ClientHello) without deadlocking
// against servers that buffer the header until target data arrives.
type vlessConn struct {
	net.Conn
	once    sync.Once
	headErr error

	deadlineMu    sync.Mutex
	readDeadline  time.Time
	writeDeadline time.Time
}

func (c *vlessConn) SetDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	c.readDeadline = t
	c.writeDeadline = t
	c.deadlineMu.Unlock()
	return c.Conn.SetDeadline(t)
}

func (c *vlessConn) SetReadDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	c.readDeadline = t
	c.deadlineMu.Unlock()
	return c.Conn.SetReadDeadline(t)
}

func (c *vlessConn) SetWriteDeadline(t time.Time) error {
	c.deadlineMu.Lock()
	c.writeDeadline = t
	c.deadlineMu.Unlock()
	return c.Conn.SetWriteDeadline(t)
}

func (c *vlessConn) Read(p []byte) (int, error) {
	c.once.Do(func() {
		c.deadlineMu.Lock()
		want := c.readDeadline
		c.deadlineMu.Unlock()
		limit := time.Now().Add(15 * time.Second)
		useTemporary := want.IsZero() || want.After(limit)
		if useTemporary {
			c.Conn.SetReadDeadline(limit)
		}
		if err := readVlessResponseHeader(c.Conn); err != nil {
			c.headErr = fmt.Errorf("vless: read response header fail: %w", err)
		}
		if useTemporary {
			c.Conn.SetReadDeadline(want)
		}
	})
	if c.headErr != nil {
		return 0, c.headErr
	}
	return c.Conn.Read(p)
}

// visionConn strips the XTLS Vision downlink padding. The server wraps every
// downlink buffer as UUID(16) | cmd | contentLen(2) | paddingLen(2) | padding |
// content while it is in padding mode. cmd == 0 means another block follows;
// cmd 1/2 mean the rest of the stream is raw (direct copy).
type visionConn struct {
	net.Conn
	uuid [16]byte

	raw      net.Conn
	takeLeft func() []byte
	useRaw   bool

	in          []byte
	out         []byte
	initialized bool
	direct      bool
	needHeader  bool
	rcontent    int
	rpadding    int
	rawAfter    bool
	splice      bool
	pendingErr  error
}

func (c *visionConn) Write(p []byte) (int, error) {
	// Splicing is one-directional here: the server may switch its downlink to a
	// raw write, but we keep our uplink wrapped in the outer TLS because we do
	// not emit client-side Vision padding to request the same switch.
	return c.Conn.Write(p)
}

func (c *visionConn) Read(p []byte) (int, error) {
	if len(c.out) == 0 && !c.direct {
		_ = c.decode()
	}
	if len(c.out) > 0 {
		n := copy(p, c.out)
		c.out = c.out[n:]
		return n, nil
	}
	if c.direct && c.useRaw && c.raw != nil {
		return c.raw.Read(p)
	}
	if c.direct {
		return c.Conn.Read(p)
	}
	if c.pendingErr != nil {
		return 0, c.pendingErr
	}
	return 0, io.EOF
}

func (c *visionConn) decode() error {
	for len(c.out) == 0 && !c.direct {
		if !c.initialized {
			if len(c.in) < 21 {
				if err := c.fill(); err != nil {
					return err
				}
				continue
			}
			if bytes.Equal(c.in[:16], c.uuid[:]) {
				c.in = c.in[16:]
				c.initialized = true
				c.needHeader = true
				continue
			}
			// Not a Vision block: the peer sent raw bytes.
			c.direct = true
			c.out = append(c.out, c.in...)
			c.in = nil
			return nil
		}
		if c.needHeader {
			if len(c.in) < 5 {
				if err := c.fill(); err != nil {
					return err
				}
				continue
			}
			cmd := c.in[0]
			c.rcontent = int(c.in[1])<<8 | int(c.in[2])
			c.rpadding = int(c.in[3])<<8 | int(c.in[4])
			c.in = c.in[5:]
			c.needHeader = false
			c.rawAfter = cmd != 0
			c.splice = cmd == 2
			continue
		}
		if c.rcontent > 0 {
			n := c.rcontent
			if n > len(c.in) {
				n = len(c.in)
			}
			if n == 0 {
				if err := c.fill(); err != nil {
					return err
				}
				continue
			}
			c.out = append(c.out, c.in[:n]...)
			c.in = c.in[n:]
			c.rcontent -= n
			continue
		}
		if c.rpadding > 0 {
			n := c.rpadding
			if n > len(c.in) {
				n = len(c.in)
			}
			if n == 0 {
				if err := c.fill(); err != nil {
					return err
				}
				continue
			}
			c.in = c.in[n:]
			c.rpadding -= n
			continue
		}
		if c.rawAfter {
			if c.splice && c.raw != nil {
				// XTLS splice: the server writes the rest of the downlink
				// directly to the TCP socket. Fold any bytes the TLS layer has
				// already buffered back into the stream, then read raw.
				if c.takeLeft != nil {
					c.in = append(c.in, c.takeLeft()...)
				}
				c.useRaw = true
			}
			c.direct = true
			c.out = append(c.out, c.in...)
			c.in = nil
			return nil
		}
		c.needHeader = true
	}
	return nil
}

func (c *visionConn) fill() error {
	tmp := make([]byte, 32*1024)
	n, err := c.Conn.Read(tmp)
	if n > 0 {
		c.in = append(c.in, tmp[:n]...)
		if err != nil {
			c.pendingErr = err
		}
		return nil
	}
	if err != nil {
		c.pendingErr = err
		return err
	}
	return nil
}

// takeTLSLeftovers extracts bytes the TLS layer has already read from the
// socket but not delivered, so XTLS splice can continue on the raw connection
// without dropping them. crypto/tls and uTLS keep decrypted leftovers in
// "input" and raw leftovers in "rawInput"; xray-core uses the same reflection.
func takeTLSLeftovers(v any) (out []byte) {
	if v == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			out = nil
		}
	}()
	t := reflect.TypeOf(v).Elem()
	base := uintptr(unsafe.Pointer(reflect.ValueOf(v).Pointer()))
	if f, ok := t.FieldByName("input"); ok {
		r := (*bytes.Reader)(unsafe.Pointer(base + f.Offset))
		if r != nil && r.Len() > 0 {
			b := make([]byte, r.Len())
			if _, err := r.Read(b); err == nil {
				out = append(out, b...)
			}
		}
	}
	if f, ok := t.FieldByName("rawInput"); ok {
		b := (*bytes.Buffer)(unsafe.Pointer(base + f.Offset))
		if b != nil && b.Len() > 0 {
			out = append(out, b.Bytes()...)
			b.Reset()
		}
	}
	return out
}

// vlessPacketConn adapts a destination-specific VLESS UDP net.Conn to net.PacketConn.
type vlessPacketConn struct {
	net.Conn
}

func (c *vlessPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, err := c.Conn.Read(b)
	if err != nil {
		return 0, nil, err
	}
	return n, c.Conn.RemoteAddr(), nil
}

func (c *vlessPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	return c.Conn.Write(b)
}

func (c *vlessPacketConn) LocalAddr() net.Addr { return c.Conn.LocalAddr() }
func (c *vlessPacketConn) SetDeadline(t time.Time) error {
	return c.Conn.SetDeadline(t)
}
func (c *vlessPacketConn) SetReadDeadline(t time.Time) error {
	return c.Conn.SetReadDeadline(t)
}
func (c *vlessPacketConn) SetWriteDeadline(t time.Time) error {
	return c.Conn.SetWriteDeadline(t)
}

// parseVlessUUID parses a VLESS UUID string. It follows xray-core behavior:
// 16-byte hex-with-dashes or any short string hashed to a UUID v5-like value.
func parseVlessUUID(s string) (uuid.UUID, error) {
	if s == "" {
		return uuid.Nil, fmt.Errorf("empty uuid")
	}
	return uuid.Parse(s)
}

func encodeVlessAddr(host string, port int) (atyp byte, b []byte, err error) {
	ip := net.ParseIP(host)
	if ip4 := ip.To4(); ip4 != nil {
		atyp = vlessAddrTypeIPv4
		b = append(b, ip4...)
	} else if ip != nil {
		atyp = vlessAddrTypeIPv6
		b = append(b, ip.To16()...)
	} else {
		if len(host) > 255 {
			return 0, nil, fmt.Errorf("vless: domain name too long")
		}
		atyp = vlessAddrTypeDomain
		b = append(b, byte(len(host)))
		b = append(b, []byte(host)...)
	}
	return atyp, b, nil
}

// fingerprintToUTLS maps common VLESS fingerprint names to utls ClientHelloIDs.
func fingerprintToUTLS(name string) *utls.ClientHelloID {
	switch name {
	case "chrome":
		return &utls.HelloChrome_Auto
	case "firefox":
		return &utls.HelloFirefox_Auto
	case "safari":
		return &utls.HelloSafari_Auto
	case "ios":
		return &utls.HelloIOS_Auto
	case "edge":
		return &utls.HelloEdge_Auto
	case "360":
		return &utls.Hello360_Auto
	case "qq":
		return &utls.HelloQQ_Auto
	case "android":
		return &utls.HelloAndroid_11_OkHttp
	default:
		return &utls.HelloChrome_Auto
	}
}

// vlessAddons mirrors xray-core proxy/vless/encoding.Addons.
type vlessAddons struct {
	Flow string `protobuf:"bytes,1,opt,name=Flow,proto3" json:"Flow,omitempty"`
	Seed []byte `protobuf:"bytes,2,opt,name=Seed,proto3" json:"Seed,omitempty"`
}

func marshalAddons(a *vlessAddons) ([]byte, error) {
	// Minimal protobuf encoding: field 1 (Flow) as length-delimited.
	// We only need Flow for the vision handshake.
	if a.Flow == "" && len(a.Seed) == 0 {
		return nil, nil
	}
	var buf []byte
	if a.Flow != "" {
		flowBytes := []byte(a.Flow)
		// field 1, wire type 2 -> (1<<3)|2 = 0x0a
		buf = append(buf, 0x0a)
		buf = append(buf, encodeVarint(uint64(len(flowBytes)))...)
		buf = append(buf, flowBytes...)
	}
	return buf, nil
}

func encodeVarint(v uint64) []byte {
	var buf [10]byte
	n := 0
	for v >= 0x80 {
		buf[n] = byte(v) | 0x80
		v >>= 7
		n++
	}
	buf[n] = byte(v)
	return buf[:n+1]
}
