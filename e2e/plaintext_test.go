package e2e

import "testing"

// TestPlaintextFrameRoundTrip：明文引导帧与密封帧共用头/分片格式，但没有 tag。
func TestPlaintextFrameRoundTrip(t *testing.T) {
	h := Header{
		Version:      Version,
		SessionIndex: 42,
		FlowID:       7,
		PacketNumber: 1,
		Frag:         &Fragment{ID: 3, Index: 0, Count: 2},
	}
	payload := []byte("hello")
	frame, err := SealPlaintext(h, payload)
	if err != nil {
		t.Fatalf("SealPlaintext: %v", err)
	}
	got, consumed, err := ParseHeader(frame)
	if err != nil {
		t.Fatalf("ParseHeader: %v", err)
	}
	if !got.IsPlaintext() {
		t.Fatal("plaintext flag lost")
	}
	if consumed != BaseHeaderLen+fragmentHeaderLen {
		t.Fatalf("consumed=%d, want %d", consumed, BaseHeaderLen+fragmentHeaderLen)
	}
	if string(frame[consumed:]) != string(payload) {
		t.Fatalf("payload mismatch: %q", frame[consumed:])
	}
}

// TestPlaintextRejectedBySealedPaths：AEAD 路径不得把明文帧当作密文处理。
func TestPlaintextRejectedBySealedPaths(t *testing.T) {
	plainHdr := Header{Version: Version, SessionIndex: 1, Flags: FlagPlaintext}
	if _, err := Seal(nil, plainHdr, []byte("x")); err == nil {
		t.Fatal("Seal must reject a plaintext frame")
	}
	frame, err := SealPlaintext(Header{Version: Version, SessionIndex: 1}, []byte("x"))
	if err != nil {
		t.Fatalf("SealPlaintext: %v", err)
	}
	if _, _, err := Open(nil, frame); err == nil {
		t.Fatal("Open must reject a plaintext frame")
	}
}
