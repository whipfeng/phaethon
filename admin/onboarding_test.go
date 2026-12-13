package admin

import (
	"encoding/base64"
	"testing"
)

func TestParseOnboardingToken(t *testing.T) {
	secret := "0123456789abcdef0123456789abcdef"
	holder, got, ok := parseOnboardingToken("pho_node1~" + secret)
	if !ok || holder != "node1" || got != secret {
		t.Fatalf("parse valid token: holder=%q secret=%q ok=%t", holder, got, ok)
	}
	for _, raw := range []string{
		"",
		"phs_node1~" + secret,
		"pho_~" + secret,
		"pho_node1~short",
		"pho_node/1~" + secret} {
		if _, _, ok := parseOnboardingToken(raw); ok {
			t.Errorf("token %q accepted", raw)
		}
	}
}

func TestNewOnboardingSecret(t *testing.T) {
	secret, prefix, err := newOnboardingSecret()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(secret)
	if err != nil || len(raw) != 32 {
		t.Fatalf("secret is not 32 random bytes: len=%d err=%v", len(raw), err)
	}
	if len(prefix) != 12 || secret[:12] != prefix {
		t.Fatalf("prefix=%q does not match secret head", prefix)
	}
	other, _, err := newOnboardingSecret()
	if err != nil {
		t.Fatal(err)
	}
	if other == secret {
		t.Fatal("secret repeated")
	}
}
