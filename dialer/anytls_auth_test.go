package dialer

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

func TestWriteAnyTLSAuthPreamble(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	password := "p@ss:word"
	go func() {
		writeAnyTLSAuth(client, password)
	}()

	server.SetReadDeadline(time.Now().Add(2 * time.Second))
	want := sha256.Sum256([]byte(password))
	head := make([]byte, 34)
	if _, err := readFull(server, head); err != nil {
		t.Fatalf("read head: %v", err)
	}
	if !bytes.Equal(head[:32], want[:]) {
		t.Fatalf("auth digest mismatch: %x", head[:32])
	}
	paddingLen := int(binary.BigEndian.Uint16(head[32:34]))
	if paddingLen < 0 || paddingLen > 2048 {
		t.Fatalf("unexpected padding length %d", paddingLen)
	}
	if paddingLen > 0 {
		pad := make([]byte, paddingLen)
		if _, err := readFull(server, pad); err != nil {
			t.Fatalf("read padding: %v", err)
		}
		for _, b := range pad {
			if b != 0 {
				t.Fatal("padding must be zero-filled")
			}
		}
	}
}

func readFull(c net.Conn, b []byte) (int, error) {
	total := 0
	for total < len(b) {
		n, err := c.Read(b[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func TestAnyTLSALPN(t *testing.T) {
	if got := anytlsALPN(nil); len(got) != 2 || got[0] != "h2" || got[1] != "http/1.1" {
		t.Fatalf("default ALPN = %v", got)
	}
	if got := anytlsALPN([]string{"h2"}); len(got) != 2 || got[1] != "http/1.1" {
		t.Fatalf("h2-only should gain http/1.1, got %v", got)
	}
	if got := anytlsALPN([]string{"h2", "http/1.1"}); len(got) != 2 {
		t.Fatalf("explicit ALPN duplicated: %v", got)
	}
}
