package dialer

import (
	"testing"

	"phaethon/config"
)

func TestVLESSRealityParams(t *testing.T) {
	p := &config.Proxy{
		RealityOpts: map[string]string{
			"public-key": "jNXHt1yRo0vDuchQlIP6Z0ZvjT3KtzVI-T4E7RoLJS0",
			"short-id":   "2edcfbb7",
		},
	}
	d := &VLESSDialer{BaseDialer: BaseDialer{Proxy: p}}
	pub, sid, err := d.realityParams()
	if err != nil {
		t.Fatalf("realityParams: %v", err)
	}
	if pub == nil {
		t.Fatal("expected public key")
	}
	want := [8]byte{0x2e, 0xdc, 0xfb, 0xb7}
	if sid != want {
		t.Fatalf("short id mismatch: got %x want %x", sid, want)
	}
}

func TestVLESSRealityParamsMissingKey(t *testing.T) {
	d := &VLESSDialer{BaseDialer: BaseDialer{Proxy: &config.Proxy{}}}
	if _, _, err := d.realityParams(); err == nil {
		t.Fatal("expected error when public key is missing")
	}
}

func TestVLESSRealityParamsBadKeyLength(t *testing.T) {
	p := &config.Proxy{RealityOpts: map[string]string{"public-key": "AAAA"}}
	d := &VLESSDialer{BaseDialer: BaseDialer{Proxy: p}}
	if _, _, err := d.realityParams(); err == nil {
		t.Fatal("expected error for non-32-byte public key")
	}
}

func TestVLESSRealityParamsBadShortID(t *testing.T) {
	p := &config.Proxy{RealityOpts: map[string]string{
		"public-key": "jNXHt1yRo0vDuchQlIP6Z0ZvjT3KtzVI-T4E7RoLJS0",
		"short-id":   "zz",
	}}
	d := &VLESSDialer{BaseDialer: BaseDialer{Proxy: p}}
	if _, _, err := d.realityParams(); err == nil {
		t.Fatal("expected error for invalid short id")
	}
}
