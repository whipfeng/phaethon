package identity

import (
	"crypto/ecdsa"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"phaethon/frame"
)

// TestIsTLSRecordPrefixDoesNotCollideWithStripeAttach proves the detector
// distinguishes a TLS handshake record from the legacy StripeAttach frame,
// which also begins with 0x16.
func TestIsTLSRecordPrefixDoesNotCollideWithStripeAttach(t *testing.T) {
	if !IsTLSRecordPrefix([]byte{0x16, 0x03, 0x01}) {
		t.Fatal("TLS handshake record prefix not detected")
	}
	payload, err := frame.EncodeStripeAttach("node-a", 7, 42)
	if err != nil {
		t.Fatalf("EncodeStripeAttach: %v", err)
	}
	buf := []byte{frame.FrameStripeAttach, byte(len(payload) >> 8), byte(len(payload))}
	buf = append(buf, payload...)
	if IsTLSRecordPrefix(buf) {
		t.Fatalf("StripeAttach frame misdetected as TLS: % x", buf[:4])
	}
	if IsTLSRecordPrefix(nil) || IsTLSRecordPrefix([]byte{0x16}) {
		t.Fatal("short prefixes must not be TLS")
	}
}

// testIdentity issues a fresh node cert for cn under the given CA and parses a
// usable Identity (the same helper CA/issuer used by identity_test.go).
func testIdentity(t *testing.T, caKey *ecdsa.PrivateKey, caDER []byte, cn string) *Identity {
	t.Helper()
	certPEM, keyPEM := issueNode(t, caKey, caDER, cn, time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	id, err := Parse(certPEM, keyPEM, pemCA(caDER))
	if err != nil {
		t.Fatalf("Parse identity %q: %v", cn, err)
	}
	return id
}

type acceptResult struct {
	conn net.Conn
	cn   string
	err  error
}

// runAccept starts a passive ServerAccept over a net.Pipe and drives the client
// side with client. The caller must have set Current(serverID) beforehand.
func runAccept(t *testing.T, optional bool, client func(net.Conn)) acceptResult {
	t.Helper()
	srv, cli := net.Pipe()
	t.Cleanup(func() { srv.Close(); cli.Close() })
	ch := make(chan acceptResult, 1)
	go func() {
		conn, cn, err := ServerAccept(srv, optional, 3*time.Second)
		if err != nil && conn != nil {
			conn.Close()
			conn = nil
		}
		ch <- acceptResult{conn: conn, cn: cn, err: err}
	}()
	go client(cli)
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("ServerAccept timed out")
		return acceptResult{}
	}
}

func tlsClient(id *Identity) func(net.Conn) {
	return func(nc net.Conn) {
		conn, _, err := ClientHandshake(nc, id, 3*time.Second)
		if err == nil && conn != nil {
			conn.Close()
		}
	}
}

func rawClient(b []byte) func(net.Conn) {
	return func(nc net.Conn) {
		_ = nc.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = nc.Write(b)
	}
}

// TestP2PMTLSRequiredMatrix covers required/required and required/optional-new
// (the passive side is the one whose policy is under test here): a TLS session
// with valid identities always authenticates, matching CN or not.
func TestP2PMTLSRequiredMatrix(t *testing.T) {
	caKey, caDER := genCA(t)
	srvID := testIdentity(t, caKey, caDER, "node-srv")
	cliID := testIdentity(t, caKey, caDER, "node-cli")

	for _, optional := range []bool{false, true} {
		SetCurrent(srvID)
		r := runAccept(t, optional, tlsClient(cliID))
		SetCurrent(nil)
		if r.err != nil {
			t.Fatalf("optional=%v: handshake failed: %v", optional, r.err)
		}
		if r.cn != "node-cli" {
			t.Fatalf("optional=%v: peer CN = %q, want node-cli", optional, r.cn)
		}
		if r.conn != nil {
			r.conn.Close()
		}
	}
}

// TestP2PMTLSWrongCARejected verifies the chain check: a client certificate
// from another CA must not authenticate.
func TestP2PMTLSWrongCARejected(t *testing.T) {
	srvKey, srvDER := genCA(t)
	otherKey, otherDER := genCA(t)
	srvID := testIdentity(t, srvKey, srvDER, "node-srv")
	otherID := testIdentity(t, otherKey, otherDER, "node-cli")

	SetCurrent(srvID)
	r := runAccept(t, false, tlsClient(otherID))
	SetCurrent(nil)
	if r.err == nil {
		t.Fatal("wrong-CA client certificate was accepted")
	}
}

// TestP2PMTLSWildcardCNRejected verifies CN=all (operator wildcard) never
// authenticates a node-to-node link.
func TestP2PMTLSWildcardCNRejected(t *testing.T) {
	caKey, caDER := genCA(t)
	srvID := testIdentity(t, caKey, caDER, "node-srv")
	allID := testIdentity(t, caKey, caDER, AllNodeID)

	SetCurrent(srvID)
	r := runAccept(t, false, tlsClient(allID))
	SetCurrent(nil)
	if r.err == nil {
		t.Fatal("CN=all client certificate was accepted")
	}
}

// TestP2PMTLSPassiveOptionalPlaintext covers the mixed-rollout path: optional
// accepts a legacy plaintext stream and replays the sniffed bytes intact.
func TestP2PMTLSPassiveOptionalPlaintext(t *testing.T) {
	caKey, caDER := genCA(t)
	srvID := testIdentity(t, caKey, caDER, "node-srv")
	wire := []byte{0x12, 0x00, 0x03, 0xaa, 0xbb, 0xcc}

	SetCurrent(srvID)
	r := runAccept(t, true, rawClient(wire))
	SetCurrent(nil)
	if r.err != nil {
		t.Fatalf("optional plaintext rejected: %v", r.err)
	}
	if r.cn != "" {
		t.Fatalf("plaintext session reported peer CN %q, want empty", r.cn)
	}
	if r.conn == nil {
		t.Fatal("optional plaintext must return the stream")
	}
	got := make([]byte, len(wire))
	if _, err := io.ReadFull(r.conn, got); err != nil {
		t.Fatalf("read replayed bytes: %v", err)
	}
	if string(got) != string(wire) {
		t.Fatalf("replayed bytes = % x, want % x", got, wire)
	}
	r.conn.Close()
}

// TestP2PMTLSRequiredPlaintextRejected covers optional/required fail: a
// plaintext active peer against a required mapping fails closed.
func TestP2PMTLSRequiredPlaintextRejected(t *testing.T) {
	caKey, caDER := genCA(t)
	srvID := testIdentity(t, caKey, caDER, "node-srv")

	SetCurrent(srvID)
	r := runAccept(t, false, rawClient([]byte{0x12, 0x00, 0x03, 0xaa, 0xbb, 0xcc}))
	SetCurrent(nil)
	if !errors.Is(r.err, ErrP2PPlaintextRejected) {
		t.Fatalf("required plaintext err = %v, want ErrP2PPlaintextRejected", r.err)
	}
}

// TestP2PMTLSNoIdentityFailsClosed covers required with no identity: neither a
// TLS-initiating peer nor plaintext can start a session.
func TestP2PMTLSNoIdentityFailsClosed(t *testing.T) {
	SetCurrent(nil)

	// TLS initiator: detection succeeds but this node cannot serve mTLS.
	r := runAccept(t, false, rawClient([]byte{0x16, 0x03, 0x01, 0x00, 0x00}))
	if !errors.Is(r.err, ErrP2PNoIdentity) {
		t.Fatalf("no-identity TLS err = %v, want ErrP2PNoIdentity", r.err)
	}

	// Optional still cannot serve TLS without a local certificate.
	r = runAccept(t, true, rawClient([]byte{0x16, 0x03, 0x01, 0x00, 0x00}))
	if !errors.Is(r.err, ErrP2PNoIdentity) {
		t.Fatalf("no-identity optional TLS err = %v, want ErrP2PNoIdentity", r.err)
	}
}

// TestP2PMTLSPassiveOptionalNoIdentityAllowsPlaintext: a node without identity
// under optional policy still accepts the legacy plaintext path (it simply
// cannot verify anyone, which optional explicitly permits).
func TestP2PMTLSPassiveOptionalNoIdentityAllowsPlaintext(t *testing.T) {
	SetCurrent(nil)
	r := runAccept(t, true, rawClient([]byte{0x12, 0x00, 0x00}))
	if r.err != nil {
		t.Fatalf("optional no-identity plaintext rejected: %v", r.err)
	}
	if r.conn != nil {
		r.conn.Close()
	}
}

// TestP2PMTLSOptionalTLSRequiresClientCert: optional permits plaintext, but a
// peer that initiates TLS must still complete full mutual authentication.
func TestP2PMTLSOptionalTLSRequiresClientCert(t *testing.T) {
	caKey, caDER := genCA(t)
	srvID := testIdentity(t, caKey, caDER, "node-srv")
	SetCurrent(srvID)
	defer SetCurrent(nil)

	srv, cli := net.Pipe()
	defer srv.Close()
	defer cli.Close()
	srvErr := make(chan error, 1)
	go func() {
		conn, _, err := ServerAccept(srv, true, 3*time.Second)
		if err == nil && conn != nil {
			conn.Close()
		}
		srvErr <- err
	}()
	_ = cli.SetDeadline(time.Now().Add(3 * time.Second))
	client := tls.Client(cli, &tls.Config{InsecureSkipVerify: true})
	if err := client.Handshake(); err != nil {
		// TLS 1.2 rejects during the handshake; TLS 1.3 reports it on first read.
		if e := <-srvErr; e == nil {
			t.Fatal("anonymous TLS client authenticated against an optional mapping")
		}
		return
	}
	// TLS 1.3: the client only learns about the server abort on the next read.
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("anonymous TLS client read succeeded against an optional mapping")
	}
	if err := <-srvErr; err == nil {
		t.Fatal("anonymous TLS client authenticated against an optional mapping")
	}
}
