package e2e

import (
	"bytes"
	"errors"
	"net"
	"testing"
)

func TestDeliveryRoundtrip(t *testing.T) {
	src := net.IPv4(100, 3, 0, 2).To4()
	dst := net.IPv4(100, 2, 0, 3).To4()
	payload := []byte("sealed-payload")
	pkt, err := BuildDelivery(src, dst, payload)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if !IsDelivery(pkt) {
		t.Fatal("IsDelivery=false")
	}
	gs, gd, gp, err := ParseDelivery(pkt)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !gs.Equal(src) || !gd.Equal(dst) || !bytes.Equal(gp, payload) {
		t.Fatalf("roundtrip mismatch: %s %s %q", gs, gd, gp)
	}
}

func TestDeliveryRejects(t *testing.T) {
	v4 := net.IPv4(1, 2, 3, 4).To4()
	if _, err := BuildDelivery(net.ParseIP("2001:db8::1"), v4, nil); !errors.Is(err, ErrDeliveryAddr) {
		t.Fatalf("ipv6 src: %v", err)
	}
	if _, _, _, err := ParseDelivery(make([]byte, DeliveryHeaderLen-1)); !errors.Is(err, ErrDeliveryShort) {
		t.Fatalf("short: %v", err)
	}
	pkt, err := BuildDelivery(v4, v4, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	badProto := append([]byte(nil), pkt...)
	badProto[9] = 4
	if _, _, _, err := ParseDelivery(badProto); !errors.Is(err, ErrDeliveryProto) {
		t.Fatalf("proto: %v", err)
	}
	badLen := append([]byte(nil), pkt...)
	badLen[2] = 0xff
	badLen[3] = 0xff
	if _, _, _, err := ParseDelivery(badLen); !errors.Is(err, ErrDeliveryLen) {
		t.Fatalf("len: %v", err)
	}
	badIHL := append([]byte(nil), pkt...)
	badIHL[0] = 0x44 // IHL=4
	if _, _, _, err := ParseDelivery(badIHL); !errors.Is(err, ErrDeliveryLen) {
		t.Fatalf("ihl: %v", err)
	}
	if IsDelivery(nil) || IsDelivery(make([]byte, 10)) {
		t.Fatal("short packet reported as delivery")
	}
}

func TestDeliveryChecksum(t *testing.T) {
	src := net.IPv4(10, 0, 0, 1).To4()
	dst := net.IPv4(10, 0, 0, 2).To4()
	pkt, err := BuildDelivery(src, dst, []byte("abc"))
	if err != nil {
		t.Fatal(err)
	}
	if got := checksum(pkt[:DeliveryHeaderLen]); got != 0 {
		t.Fatalf("checksum verify = 0x%04x", got)
	}
}
