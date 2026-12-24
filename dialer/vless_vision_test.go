package dialer

import (
	"net"
	"testing"
	"time"
)

func TestEncodeVlessAddrTypes(t *testing.T) {
	cases := []struct {
		host  string
		atyp  byte
		check func([]byte) bool
	}{
		{"1.2.3.4", 1, func(b []byte) bool { return len(b) == 4 && b[0] == 1 && b[3] == 4 }},
		{"example.com", 2, func(b []byte) bool { return len(b) == 12 && b[0] == 11 }},
		{"2001:db8::1", 3, func(b []byte) bool { return len(b) == 16 }},
	}
	for _, c := range cases {
		atyp, b, err := encodeVlessAddr(c.host, 443)
		if err != nil {
			t.Fatalf("%s: %v", c.host, err)
		}
		if atyp != c.atyp {
			t.Fatalf("%s: atyp=%d want %d", c.host, atyp, c.atyp)
		}
		if !c.check(b) {
			t.Fatalf("%s: bad address bytes %x", c.host, b)
		}
	}
}

func TestVisionConnStripsPaddingAndSwitchesToRaw(t *testing.T) {
	var u [16]byte
	for i := range u {
		u[i] = byte(i + 1)
	}
	block := func(cmd byte, content, padding string) []byte {
		b := []byte{cmd, byte(len(content) >> 8), byte(len(content)), byte(len(padding) >> 8), byte(len(padding))}
		b = append(b, content...)
		b = append(b, padding...)
		return b
	}
	var stream []byte
	stream = append(stream, u[:]...)
	stream = append(stream, block(0, "hello", "pad")...)
	stream = append(stream, block(2, "world", "")...)
	stream = append(stream, []byte("RAWDATA")...)

	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	go func() {
		server.Write(stream)
	}()

	vc := &visionConn{Conn: client, uuid: u}
	buf := make([]byte, 64)
	var got []byte
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	for len(got) < len("helloworldRAWDATA") {
		n, err := vc.Read(buf)
		if err != nil {
			break
		}
		got = append(got, buf[:n]...)
	}
	if string(got) != "helloworldRAWDATA" {
		t.Fatalf("got %q", got)
	}
}
