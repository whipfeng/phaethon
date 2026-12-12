// Package e2e implements the end-to-end sealed packet format carried inside the
// mesh delivery header (IP protocol 253). The delivery header routes the packet
// to the owner node; only the owner can open the sealed payload.
//
// The per-packet header is deliberately extensible: a fixed hot-path prefix is
// followed by an optional fragment header and an optional TLV extension area.
// Unknown non-critical extensions are preserved/skipped; unknown critical ones
// are rejected.
//
// See docs/plans/e2e-data-plane-design.md.
package e2e

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	// ProtocolNumber is the internal IP protocol used for sealed packets.
	// 253 is in the RFC 3692 experimentation range; the header is only carried
	// inside phaethon P2P frames, never exposed to middleboxes.
	ProtocolNumber = 253

	// ControlPort is the mesh-internal TCP port used only for the E2E handshake.
	// It is served by the built-in connection handler on every node; data never
	// flows over it (only TLS capabilities + confirmation).
	ControlPort = 26909

	Version = 1

	// BaseHeaderLen is the fixed hot-path prefix. hdrLen byte covers the whole
	// header (base + fragment + extensions).
	BaseHeaderLen = 20
	TagLen        = 16

	// FragmentHeaderLen is the per-fragment header appended after the base
	// header when the packet is fragmented before sealing.
	FragmentHeaderLen = 12

	FlagFragmented = 1 << 0
	FlagControl    = 1 << 1
	FlagExtensions = 1 << 2
	// FlagPlaintext marks an unsealed bootstrap frame: same header and
	// fragmentation as sealed E2E, but the payload is plaintext and has no
	// AEAD tag. Only the TCP handshake flow (ControlPort) may use it.
	FlagPlaintext = 1 << 3

	// ExtCritical marks an extension that a parser must understand. Bits below
	// are available for the extension type.
	ExtCritical = 0x80

	fragmentHeaderLen = FragmentHeaderLen
	maxHeaderLen      = 255
)

var (
	ErrShortHeader   = errors.New("e2e: short header")
	ErrVersion       = errors.New("e2e: unsupported version")
	ErrFlags         = errors.New("e2e: unknown flags")
	ErrFragment      = errors.New("e2e: invalid fragment header")
	ErrEmptySession  = errors.New("e2e: empty session id")
	ErrHeaderLen     = errors.New("e2e: invalid header length")
	ErrHeaderTooLong = errors.New("e2e: header exceeds 255 bytes")
	ErrExtension     = errors.New("e2e: malformed extension")
	ErrUnknownExt    = errors.New("e2e: unknown critical extension")
)

// Fragment describes one piece of an E2E-layer fragmented payload. Fragmentation
// happens before encryption on the ingress and reassembly happens on the owner.
type Fragment struct {
	ID     uint32 // reassembly group; distinguishes concurrent fragmented packets
	Index  uint16 // 0-based
	Count  uint16 // total fragments, >= 1
	Offset uint32 // byte offset in the reassembled packet
}

// Extension is one TLV entry. Type&ExtCritical must be understood by the parser.
type Extension struct {
	Type  uint8
	Value []byte
}

// Header is the visible E2E header. It is authenticated as AEAD additional
// data; the delivery IP header is not part of the AAD (transit TTL/checksum are
// mutable).
type Header struct {
	Version      uint8
	Flags        uint8
	KeyPhase     uint8
	SessionIndex uint32
	FlowID       uint32
	PacketNumber uint64
	Frag         *Fragment
	Extensions   []Extension
}

// IsPlaintext reports whether this is an unsealed bootstrap frame.
func (h Header) IsPlaintext() bool {
	return h.Flags&FlagPlaintext != 0
}

// Marshal encodes the header. The fragment header and extension TLV area are
// appended when present.
func (h Header) Marshal() ([]byte, error) {
	if h.Version != Version {
		return nil, ErrVersion
	}
	if h.SessionIndex == 0 {
		return nil, ErrEmptySession
	}
	flags := h.Flags
	if h.Frag != nil {
		flags |= FlagFragmented
		if err := validateFragment(h.Frag); err != nil {
			return nil, err
		}
	} else if flags&FlagFragmented != 0 {
		return nil, ErrFragment
	}
	if len(h.Extensions) > 0 {
		flags |= FlagExtensions
	} else if flags&FlagExtensions != 0 {
		return nil, ErrExtension
	}
	if flags&^(FlagFragmented|FlagControl|FlagExtensions|FlagPlaintext) != 0 {
		return nil, ErrFlags
	}

	total := BaseHeaderLen
	if h.Frag != nil {
		total += fragmentHeaderLen
	}
	extLen := 0
	for _, e := range h.Extensions {
		if len(e.Value) > 255 {
			return nil, fmt.Errorf("%w: extension %d value too long", ErrExtension, e.Type)
		}
		extLen += 2 + len(e.Value)
	}
	total += extLen
	if total > maxHeaderLen {
		return nil, ErrHeaderTooLong
	}

	b := make([]byte, total)
	b[0] = h.Version
	b[1] = flags
	b[2] = byte(total)
	b[3] = h.KeyPhase
	binary.BigEndian.PutUint32(b[4:8], h.SessionIndex)
	binary.BigEndian.PutUint32(b[8:12], h.FlowID)
	binary.BigEndian.PutUint64(b[12:20], h.PacketNumber)

	off := BaseHeaderLen
	if h.Frag != nil {
		binary.BigEndian.PutUint32(b[off:off+4], h.Frag.ID)
		binary.BigEndian.PutUint16(b[off+4:off+6], h.Frag.Index)
		binary.BigEndian.PutUint16(b[off+6:off+8], h.Frag.Count)
		binary.BigEndian.PutUint32(b[off+8:off+12], h.Frag.Offset)
		off += fragmentHeaderLen
	}
	for _, e := range h.Extensions {
		b[off] = e.Type
		b[off+1] = byte(len(e.Value))
		copy(b[off+2:], e.Value)
		off += 2 + len(e.Value)
	}
	return b, nil
}

// ParseHeader decodes the header and returns the number of bytes consumed.
func ParseHeader(b []byte) (Header, int, error) {
	if len(b) < BaseHeaderLen {
		return Header{}, 0, ErrShortHeader
	}
	if b[0] != Version {
		return Header{}, 0, ErrVersion
	}
	flags := b[1]
	if flags&^(FlagFragmented|FlagControl|FlagExtensions|FlagPlaintext) != 0 {
		return Header{}, 0, ErrFlags
	}
	hdrLen := int(b[2])
	if hdrLen < BaseHeaderLen || hdrLen > len(b) {
		return Header{}, 0, ErrHeaderLen
	}
	sessionIndex := binary.BigEndian.Uint32(b[4:8])
	if sessionIndex == 0 {
		return Header{}, 0, ErrEmptySession
	}
	h := Header{
		Version:      b[0],
		Flags:        flags,
		KeyPhase:     b[3],
		SessionIndex: sessionIndex,
		FlowID:       binary.BigEndian.Uint32(b[8:12]),
		PacketNumber: binary.BigEndian.Uint64(b[12:20]),
	}

	off := BaseHeaderLen
	if flags&FlagFragmented != 0 {
		if hdrLen < off+fragmentHeaderLen {
			return Header{}, 0, ErrHeaderLen
		}
		frag := &Fragment{
			ID:     binary.BigEndian.Uint32(b[off : off+4]),
			Index:  binary.BigEndian.Uint16(b[off+4 : off+6]),
			Count:  binary.BigEndian.Uint16(b[off+6 : off+8]),
			Offset: binary.BigEndian.Uint32(b[off+8 : off+12]),
		}
		if err := validateFragment(frag); err != nil {
			return Header{}, 0, err
		}
		h.Frag = frag
		off += fragmentHeaderLen
	}
	if flags&FlagExtensions != 0 {
		for off < hdrLen {
			if off+2 > hdrLen {
				return Header{}, 0, ErrExtension
			}
			typ := b[off]
			l := int(b[off+1])
			off += 2
			if off+l > hdrLen {
				return Header{}, 0, ErrExtension
			}
			val := append([]byte(nil), b[off:off+l]...)
			off += l
			if typ&ExtCritical != 0 {
				return Header{}, 0, fmt.Errorf("%w: type=0x%02x", ErrUnknownExt, typ)
			}
			h.Extensions = append(h.Extensions, Extension{Type: typ, Value: val})
		}
	}
	if off != hdrLen {
		return Header{}, 0, ErrHeaderLen
	}
	return h, hdrLen, nil
}

func validateFragment(f *Fragment) error {
	if f == nil || f.Count == 0 || f.Index >= f.Count {
		return fmt.Errorf("%w: index=%d count=%d", ErrFragment, fragIndex(f), fragCount(f))
	}
	return nil
}

func fragIndex(f *Fragment) int {
	if f == nil {
		return -1
	}
	return int(f.Index)
}

func fragCount(f *Fragment) int {
	if f == nil {
		return 0
	}
	return int(f.Count)
}
