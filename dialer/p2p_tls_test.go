package dialer

import (
	"errors"
	"testing"

	"phaethon/config"
	"phaethon/frame"
	"phaethon/identity"
)

// TestDialActiveP2PPolicy locks the active-side policy matrix:
// no identity + required fails closed; no identity + optional is plaintext;
// identity present uses mTLS; optional retries plaintext after a failed
// handshake (legacy peer interop).
func identityOptional(v bool) *bool { return &v }

func TestDialActiveP2PPolicy(t *testing.T) {
	t.Cleanup(func() { identity.SetCurrent(nil) })
	oldDefault := config.P2PIdentityOptionalDefault()
	config.SetP2PIdentityOptionalDefault(false)
	t.Cleanup(func() { config.SetP2PIdentityOptionalDefault(oldDefault) })

	// No identity + required (zero value): fail closed before dialing.
	identity.SetCurrent(nil)
	p := &config.Proxy{Name: "n", Type: config.ProxyTROJAN}
	called := ""
	_, err := dialActiveP2P(p, func(secure bool) (frame.FrameTransport, error) {
		if secure {
			called = "secure"
		} else {
			called = "plaintext"
		}
		return nil, nil
	})
	if !errors.Is(err, errP2PIdentityRequired) {
		t.Fatalf("no identity + required err = %v, want errP2PIdentityRequired", err)
	}
	if called != "" {
		t.Fatalf("required/no-identity must not dial, got %q", called)
	}

	// No identity + optional: legacy plaintext.
	p.P2PIdentityOptional = identityOptional(true)
	called = ""
	if _, err := dialActiveP2P(p, func(secure bool) (frame.FrameTransport, error) {
		if secure {
			called = "secure"
		} else {
			called = "plaintext"
		}
		return nil, nil
	}); err != nil {
		t.Fatalf("optional/no-identity err = %v", err)
	}
	if called != "plaintext" {
		t.Fatalf("optional/no-identity dialed %q, want plaintext", called)
	}

	// Identity present + required: mTLS.
	identity.SetCurrent(&identity.Identity{NodeID: "node"})
	p.P2PIdentityOptional = identityOptional(false)
	called = ""
	if _, err := dialActiveP2P(p, func(secure bool) (frame.FrameTransport, error) {
		if secure {
			called = "secure"
		} else {
			called = "plaintext"
		}
		return nil, nil
	}); err != nil {
		t.Fatalf("identity + required err = %v", err)
	}
	if called != "secure" {
		t.Fatalf("identity + required dialed %q, want secure", called)
	}

	// Identity present + optional + secure handshake failure: retry plaintext.
	p.P2PIdentityOptional = identityOptional(true)
	var seq []string
	if _, err := dialActiveP2P(p, func(secure bool) (frame.FrameTransport, error) {
		if secure {
			seq = append(seq, "secure")
			return nil, errors.New("simulated mTLS failure")
		}
		seq = append(seq, "plaintext")
		return nil, nil
	}); err != nil {
		t.Fatalf("optional fallback err = %v", err)
	}
	if len(seq) != 2 || seq[0] != "secure" || seq[1] != "plaintext" {
		t.Fatalf("optional fallback sequence = %v, want [secure plaintext]", seq)
	}
}
