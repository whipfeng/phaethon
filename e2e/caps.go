package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
)

// AEAD algorithm identifiers negotiated during the handshake.
const (
	AEADAESGCM           uint8 = 1
	AEADChaCha20Poly1305 uint8 = 2
)

// Capability flags (negotiated as an intersection).
const (
	CapFragmentation uint32 = 1 << 0
	CapFlowID        uint32 = 1 << 1
	CapControl       uint32 = 1 << 2
)

var (
	ErrVersionMismatch = errors.New("e2e: capability version mismatch")
	ErrNoCommonAEAD    = errors.New("e2e: no common AEAD algorithm")
	ErrBadCapabilities = errors.New("e2e: malformed capabilities")
	ErrConfirmMismatch = errors.New("e2e: negotiated parameters differ")
)

// Capabilities is exchanged inside the authenticated TLS channel before the
// sealed confirmation. It is control-plane data, so JSON is acceptable here.
type Capabilities struct {
	Version    uint8   `json:"v"`
	AEADs      []uint8 `json:"aeads"`
	Flags      uint32  `json:"flags"`
	MaxPayload uint32  `json:"max,omitempty"` // 0 = no local limit
	// Recover asks the passive side to replay its recent small packets after
	// this handshake. The initiator sets it after receiving a sealed packet with
	// an unknown session (the peer restarted and lost its keys), so packets it
	// sent just before the handshake are not lost. Not negotiated: it is a
	// one-shot request carried inside the authenticated TLS channel.
	Recover bool `json:"rec,omitempty"`
}

// Negotiated is the agreed subset used by both sides.
type Negotiated struct {
	Version    uint8
	AEAD       uint8
	Flags      uint32
	MaxPayload uint32
}

// DefaultCapabilities advertises v1 with both supported AEADs and fragmentation
// plus flow-label support.
func DefaultCapabilities() Capabilities {
	return Capabilities{
		Version: Version,
		AEADs:   []uint8{AEADAESGCM, AEADChaCha20Poly1305},
		Flags:   CapFragmentation | CapFlowID | CapControl,
	}
}

func (c Capabilities) normalize() Capabilities {
	if c.Version == 0 {
		c.Version = Version
	}
	if len(c.AEADs) == 0 {
		c.AEADs = DefaultCapabilities().AEADs
	}
	return c
}

// negotiate validates the peer's capabilities and derives the common subset.
func negotiate(local, peer Capabilities) (Negotiated, error) {
	local = local.normalize()
	peer = peer.normalize()
	if local.Version != peer.Version {
		return Negotiated{}, fmt.Errorf("%w: local=%d peer=%d", ErrVersionMismatch, local.Version, peer.Version)
	}
	if local.Version != Version {
		return Negotiated{}, fmt.Errorf("%w: unsupported %d", ErrVersionMismatch, local.Version)
	}
	alg, ok := chooseAEAD(local.AEADs, peer.AEADs)
	if !ok {
		return Negotiated{}, fmt.Errorf("%w: local=%v peer=%v", ErrNoCommonAEAD, local.AEADs, peer.AEADs)
	}
	return Negotiated{
		Version:    local.Version,
		AEAD:       alg,
		Flags:      local.Flags & peer.Flags,
		MaxPayload: minNonZero(local.MaxPayload, peer.MaxPayload),
	}, nil
}

func chooseAEAD(local, peer []uint8) (uint8, bool) {
	for _, a := range local {
		if a != AEADAESGCM && a != AEADChaCha20Poly1305 {
			continue
		}
		for _, b := range peer {
			if a == b {
				return a, true
			}
		}
	}
	return 0, false
}

func minNonZero(a, b uint32) uint32 {
	switch {
	case a == 0:
		return b
	case b == 0:
		return a
	case a < b:
		return a
	default:
		return b
	}
}

func marshalCapabilities(c Capabilities) ([]byte, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadCapabilities, err)
	}
	return b, nil
}

func unmarshalCapabilities(b []byte) (Capabilities, error) {
	var c Capabilities
	if err := json.Unmarshal(b, &c); err != nil {
		return Capabilities{}, fmt.Errorf("%w: %v", ErrBadCapabilities, err)
	}
	return c, nil
}
