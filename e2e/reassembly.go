package e2e

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

var (
	ErrNotFragmented    = errors.New("e2e: packet is not fragmented")
	ErrFragmentConflict = errors.New("e2e: conflicting fragment")
	ErrFragmentTooLarge = errors.New("e2e: fragmented packet exceeds limit")
	ErrFragmentGap      = errors.New("e2e: fragments do not form a contiguous packet")
	ErrTooManyGroups    = errors.New("e2e: too many reassembly groups")
)

// Piece is one fragment produced by SplitPayload.
type Piece struct {
	Frag    Fragment
	Payload []byte
}

// SplitPayload cuts plaintext into E2E-layer fragments. Fragmentation happens
// before AEAD sealing so transit never sees plaintext.
func SplitPayload(id uint32, plaintext []byte, maxChunk int) ([]Piece, error) {
	if maxChunk <= 0 {
		return nil, fmt.Errorf("%w: maxChunk=%d", ErrFragment, maxChunk)
	}
	count := (len(plaintext) + maxChunk - 1) / maxChunk
	if count == 0 {
		count = 1
	}
	if count > 65535 {
		return nil, fmt.Errorf("%w: too many fragments (%d)", ErrFragment, count)
	}
	out := make([]Piece, 0, count)
	for i := 0; i < count; i++ {
		start := i * maxChunk
		end := start + maxChunk
		if end > len(plaintext) {
			end = len(plaintext)
		}
		out = append(out, Piece{
			Frag: Fragment{
				ID:     id,
				Index:  uint16(i),
				Count:  uint16(count),
				Offset: uint32(start),
			},
			Payload: plaintext[start:end],
		})
	}
	return out, nil
}

type fragmentKey struct {
	Session uint32
	Group   uint32
}

type fragmentChunk struct {
	off  uint32
	data []byte
}

type fragmentGroup struct {
	created time.Time
	count   uint16
	bytes   int
	chunks  map[uint16]fragmentChunk
}

// Reassembler collects E2E fragments for a receiver. Groups are scoped by
// (sessionIndex, fragment group id).
type Reassembler struct {
	mu        sync.Mutex
	groups    map[fragmentKey]*fragmentGroup
	maxGroups int
	maxBytes  int
	timeout   time.Duration
	now       func() time.Time
}

// NewReassembler builds a bounded reassembler. maxGroups/maxBytes <= 0 mean
// unlimited; timeout <= 0 disables expiry.
func NewReassembler(maxGroups, maxBytes int, timeout time.Duration) *Reassembler {
	return &Reassembler{
		groups:    make(map[fragmentKey]*fragmentGroup),
		maxGroups: maxGroups,
		maxBytes:  maxBytes,
		timeout:   timeout,
		now:       time.Now,
	}
}

// Add records one fragment. It returns (packet, true, nil) when the group is
// complete.
func (r *Reassembler) Add(h Header, payload []byte) ([]byte, bool, error) {
	if h.Frag == nil {
		return nil, false, ErrNotFragmented
	}
	if err := validateFragment(h.Frag); err != nil {
		return nil, false, err
	}
	now := r.now()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweepLocked(now)

	key := fragmentKey{Session: h.SessionIndex, Group: h.Frag.ID}
	g := r.groups[key]
	if g == nil {
		if r.maxGroups > 0 && len(r.groups) >= r.maxGroups {
			return nil, false, ErrTooManyGroups
		}
		g = &fragmentGroup{
			created: now,
			count:   h.Frag.Count,
			chunks:  make(map[uint16]fragmentChunk),
		}
		r.groups[key] = g
	} else if g.count != h.Frag.Count {
		return nil, false, fmt.Errorf("%w: count %d != %d", ErrFragmentConflict, h.Frag.Count, g.count)
	}

	if old, ok := g.chunks[h.Frag.Index]; ok {
		if string(old.data) != string(payload) || old.off != h.Frag.Offset {
			return nil, false, ErrFragmentConflict
		}
		return nil, false, nil // duplicate, keep waiting
	}
	g.chunks[h.Frag.Index] = fragmentChunk{off: h.Frag.Offset, data: append([]byte(nil), payload...)}
	g.bytes += len(payload)
	if r.maxBytes > 0 && g.bytes > r.maxBytes {
		delete(r.groups, key)
		return nil, false, ErrFragmentTooLarge
	}
	if len(g.chunks) < int(g.count) {
		return nil, false, nil
	}

	parts := make([]fragmentChunk, 0, len(g.chunks))
	for _, c := range g.chunks {
		parts = append(parts, c)
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].off < parts[j].off })
	var out []byte
	expected := uint32(0)
	for _, p := range parts {
		if p.off != expected {
			delete(r.groups, key)
			return nil, false, ErrFragmentGap
		}
		out = append(out, p.data...)
		expected += uint32(len(p.data))
	}
	delete(r.groups, key)
	return out, true, nil
}

// Sweep drops expired groups.
func (r *Reassembler) Sweep() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweepLocked(r.now())
}

func (r *Reassembler) sweepLocked(now time.Time) {
	if r.timeout <= 0 {
		return
	}
	for k, g := range r.groups {
		if now.Sub(g.created) > r.timeout {
			delete(r.groups, k)
		}
	}
}
