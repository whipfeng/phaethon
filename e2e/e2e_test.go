package e2e

import (
	"bytes"
	"errors"
	"net/netip"
	"testing"
)

func TestHeaderRoundtrip(t *testing.T) {
	h := Header{
		Version:      Version,
		KeyPhase:     2,
		SessionIndex: 0x11223344,
		FlowID:       0xdeadbeef,
		PacketNumber: 42,
	}
	b, err := h.Marshal()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if len(b) != BaseHeaderLen {
		t.Fatalf("len=%d want %d", len(b), BaseHeaderLen)
	}
	got, consumed, err := ParseHeader(b)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if consumed != BaseHeaderLen {
		t.Fatalf("consumed=%d", consumed)
	}
	if got.SessionIndex != h.SessionIndex || got.FlowID != h.FlowID || got.PacketNumber != h.PacketNumber || got.KeyPhase != h.KeyPhase {
		t.Fatalf("roundtrip mismatch: %+v vs %+v", got, h)
	}
	if got.Frag != nil || len(got.Extensions) != 0 {
		t.Fatalf("unexpected fragment/extensions: %+v %+v", got.Frag, got.Extensions)
	}
}

func TestHeaderFragmentRoundtrip(t *testing.T) {
	h := Header{
		Version:      Version,
		SessionIndex: 7,
		FlowID:       9,
		PacketNumber: 100,
		Frag:         &Fragment{ID: 0xabcdef, Index: 1, Count: 3, Offset: 1400},
	}
	b, err := h.Marshal()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if len(b) != BaseHeaderLen+fragmentHeaderLen {
		t.Fatalf("len=%d", len(b))
	}
	got, consumed, err := ParseHeader(b)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if consumed != len(b) || got.Flags&FlagFragmented == 0 {
		t.Fatalf("fragment flag missing: %+v", got)
	}
	if got.Frag == nil || *got.Frag != *h.Frag {
		t.Fatalf("fragment mismatch: %+v", got.Frag)
	}
}

func TestHeaderExtensionsRoundtrip(t *testing.T) {
	h := Header{
		Version:      Version,
		SessionIndex: 11,
		FlowID:       12,
		PacketNumber: 13,
		Extensions: []Extension{
			{Type: 0x01, Value: []byte("xy")},
			{Type: 0x02, Value: nil},
		},
	}
	b, err := h.Marshal()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got, consumed, err := ParseHeader(b)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if consumed != len(b) || got.Flags&FlagExtensions == 0 {
		t.Fatalf("extension flag missing: %+v", got)
	}
	if len(got.Extensions) != 2 || got.Extensions[0].Type != 0x01 || string(got.Extensions[0].Value) != "xy" || got.Extensions[1].Type != 0x02 {
		t.Fatalf("extensions mismatch: %+v", got.Extensions)
	}
}

func TestHeaderRejects(t *testing.T) {
	if _, err := (Header{Version: 2, SessionIndex: 1}).Marshal(); !errors.Is(err, ErrVersion) {
		t.Fatalf("version: %v", err)
	}
	if _, err := (Header{Version: Version, Flags: 0x80, SessionIndex: 1}).Marshal(); !errors.Is(err, ErrFlags) {
		t.Fatalf("flags: %v", err)
	}
	if _, err := (Header{Version: Version}).Marshal(); !errors.Is(err, ErrEmptySession) {
		t.Fatalf("session: %v", err)
	}
	if _, err := (Header{Version: Version, SessionIndex: 1, Frag: &Fragment{Index: 3, Count: 3}}).Marshal(); !errors.Is(err, ErrFragment) {
		t.Fatalf("fragment bounds: %v", err)
	}
	if _, err := (Header{Version: Version, Flags: FlagFragmented, SessionIndex: 1}).Marshal(); !errors.Is(err, ErrFragment) {
		t.Fatalf("fragment flag without header: %v", err)
	}
	if _, err := (Header{Version: Version, Flags: FlagExtensions, SessionIndex: 1}).Marshal(); !errors.Is(err, ErrExtension) {
		t.Fatalf("extension flag without extensions: %v", err)
	}
	if _, _, err := ParseHeader(make([]byte, BaseHeaderLen-1)); !errors.Is(err, ErrShortHeader) {
		t.Fatalf("short: %v", err)
	}

	valid, err := (Header{Version: Version, SessionIndex: 1}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	badLen := append([]byte(nil), valid...)
	badLen[2] = BaseHeaderLen - 1
	if _, _, err := ParseHeader(badLen); !errors.Is(err, ErrHeaderLen) {
		t.Fatalf("bad hdrLen: %v", err)
	}
	trailing := append([]byte(nil), valid...)
	trailing = append(trailing, 0)
	trailing[2] = BaseHeaderLen + 1
	if _, _, err := ParseHeader(trailing); !errors.Is(err, ErrHeaderLen) {
		t.Fatalf("trailing bytes: %v", err)
	}

	critical, err := (Header{
		Version:      Version,
		SessionIndex: 1,
		Extensions:   []Extension{{Type: ExtCritical | 0x01, Value: []byte("x")}},
	}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ParseHeader(critical); !errors.Is(err, ErrUnknownExt) {
		t.Fatalf("critical extension: %v", err)
	}
}

func testSeal(t *testing.T) []byte {
	t.Helper()
	key := bytes.Repeat([]byte{0x42}, KeyLen)
	aead, err := NewAESGCM(key)
	if err != nil {
		t.Fatal(err)
	}
	plaintext := []byte("a complete original IP packet")
	h := Header{
		Version:      Version,
		SessionIndex: 0xabcdef,
		FlowID:       77,
		PacketNumber: 5,
	}
	pkt, err := Seal(aead, h, plaintext)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	gh, pt, err := Open(aead, pkt)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if gh.SessionIndex != h.SessionIndex || gh.PacketNumber != h.PacketNumber || !bytes.Equal(pt, plaintext) {
		t.Fatalf("open mismatch: %+v %q", gh, pt)
	}
	return pkt
}

func TestSealOpenTamper(t *testing.T) {
	pkt := testSeal(t)
	key := bytes.Repeat([]byte{0x42}, KeyLen)
	aead, _ := NewAESGCM(key)

	bad := append([]byte(nil), pkt...)
	bad[len(bad)-1] ^= 0xff
	if _, _, err := Open(aead, bad); !errors.Is(err, ErrOpenFailed) {
		t.Fatalf("ciphertext tamper: %v", err)
	}

	bad2 := append([]byte(nil), pkt...)
	bad2[8] ^= 0x01 // FlowID
	if _, _, err := Open(aead, bad2); !errors.Is(err, ErrOpenFailed) {
		t.Fatalf("header tamper: %v", err)
	}

	other, _ := NewAESGCM(bytes.Repeat([]byte{0x43}, KeyLen))
	if _, _, err := Open(other, pkt); !errors.Is(err, ErrOpenFailed) {
		t.Fatalf("wrong key: %v", err)
	}
}

func TestChaChaSealOpen(t *testing.T) {
	key := bytes.Repeat([]byte{0x24}, KeyLen)
	aead, err := NewChaCha20Poly1305(key)
	if err != nil {
		t.Fatal(err)
	}
	h := Header{Version: Version, SessionIndex: 9, PacketNumber: 1}
	pkt, err := Seal(aead, h, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if _, pt, err := Open(aead, pkt); err != nil || string(pt) != "x" {
		t.Fatalf("open: %v %q", err, pt)
	}
}

func TestReplayWindow(t *testing.T) {
	var w ReplayWindow
	for _, pn := range []uint64{1, 2, 3} {
		if !w.Accept(pn) {
			t.Fatalf("accept %d", pn)
		}
	}
	if w.Accept(2) {
		t.Fatal("duplicate accepted")
	}
	if !w.Accept(0) {
		t.Fatal("old-but-in-window rejected")
	}
	if w.Accept(0) {
		t.Fatal("duplicate old accepted")
	}
	if !w.Accept(5000) {
		t.Fatal("large jump rejected")
	}
	if w.Accept(1) {
		t.Fatal("ancient packet accepted")
	}
	if !w.Accept(4999) {
		t.Fatal("within-window out of order rejected")
	}
	if w.Accept(4999) {
		t.Fatal("duplicate within window accepted")
	}
}

func TestFlowIDSymmetric(t *testing.T) {
	a := netip.MustParseAddrPort("1.1.1.1:1234")
	b := netip.MustParseAddrPort("2.2.2.2:80")
	x := FlowIDFor(6, a, b)
	if y := FlowIDFor(6, b, a); x != y {
		t.Fatalf("direction asymmetric: %x vs %x", x, y)
	}
	if x == FlowIDFor(17, a, b) {
		t.Fatal("protocol not part of flow id")
	}
	if x == FlowIDFor(6, a, netip.MustParseAddrPort("2.2.2.2:81")) {
		t.Fatal("port not part of flow id")
	}
	a6 := netip.MustParseAddrPort("[::ffff:1.1.1.1]:1234")
	b6 := netip.MustParseAddrPort("[::ffff:2.2.2.2]:80")
	if FlowIDFor(6, a6, b6) != x {
		t.Fatal("mapped address not normalized")
	}
}
