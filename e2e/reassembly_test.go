package e2e

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

func fragHeader(index uint16, frag Fragment) Header {
	return Header{
		Version:      Version,
		SessionIndex: 1,
		PacketNumber: uint64(index) + 1,
		Frag:         &frag,
	}
}

func TestSplitReassemble(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789"), 250)
	pieces, err := SplitPayload(7, data, 1000)
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	if len(pieces) != 3 {
		t.Fatalf("pieces=%d", len(pieces))
	}
	r := NewReassembler(4, 1<<20, time.Minute)
	var out []byte
	complete := false
	for _, i := range []int{2, 0, 1} {
		p := pieces[i]
		buf, done, err := r.Add(fragHeader(p.Frag.Index, p.Frag), p.Payload)
		if err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
		if done {
			out = buf
			complete = true
		}
	}
	if !complete || !bytes.Equal(out, data) {
		t.Fatalf("reassembly mismatch: complete=%v len=%d", complete, len(out))
	}
}

func TestReassemblyConflict(t *testing.T) {
	r := NewReassembler(4, 1<<20, time.Minute)
	f := Fragment{ID: 1, Index: 0, Count: 2, Offset: 0}
	if _, done, err := r.Add(fragHeader(0, f), []byte("aa")); err != nil || done {
		t.Fatalf("first: %v %v", err, done)
	}
	if _, done, err := r.Add(fragHeader(0, f), []byte("aa")); err != nil || done {
		t.Fatalf("duplicate: %v %v", err, done)
	}
	if _, _, err := r.Add(fragHeader(0, f), []byte("bb")); !errors.Is(err, ErrFragmentConflict) {
		t.Fatalf("conflict: %v", err)
	}
}

func TestReassemblyGap(t *testing.T) {
	r := NewReassembler(4, 1<<20, time.Minute)
	a := Fragment{ID: 2, Index: 0, Count: 2, Offset: 0}
	b := Fragment{ID: 2, Index: 1, Count: 2, Offset: 100} // hole at 10..99
	if _, done, err := r.Add(fragHeader(0, a), bytes.Repeat([]byte("x"), 10)); err != nil || done {
		t.Fatalf("a: %v %v", err, done)
	}
	if _, _, err := r.Add(fragHeader(1, b), bytes.Repeat([]byte("y"), 10)); !errors.Is(err, ErrFragmentGap) {
		t.Fatalf("gap: %v", err)
	}
}

func TestReassemblyLimitsAndTimeout(t *testing.T) {
	now := time.Unix(1000, 0)
	r := NewReassembler(1, 8, time.Minute)
	r.now = func() time.Time { return now }

	f := Fragment{ID: 3, Index: 0, Count: 2, Offset: 0}
	if _, _, err := r.Add(fragHeader(0, f), bytes.Repeat([]byte("x"), 9)); !errors.Is(err, ErrFragmentTooLarge) {
		t.Fatalf("too large: %v", err)
	}

	// Fill the single group slot, then a different group must be rejected.
	g1 := Fragment{ID: 4, Index: 0, Count: 2, Offset: 0}
	if _, _, err := r.Add(fragHeader(0, g1), []byte("x")); err != nil {
		t.Fatalf("g1: %v", err)
	}
	g2 := Fragment{ID: 5, Index: 0, Count: 2, Offset: 0}
	if _, _, err := r.Add(fragHeader(0, g2), []byte("y")); !errors.Is(err, ErrTooManyGroups) {
		t.Fatalf("too many groups: %v", err)
	}

	// Expire the group; the previously stored fragment is gone.
	now = now.Add(2 * time.Minute)
	r.Sweep()
	if _, done, err := r.Add(fragHeader(1, Fragment{ID: 4, Index: 1, Count: 2, Offset: 1}), []byte("z")); err != nil || done {
		t.Fatalf("after sweep: %v %v", err, done)
	}
}

func TestSplitEmpty(t *testing.T) {
	pieces, err := SplitPayload(9, nil, 100)
	if err != nil || len(pieces) != 1 {
		t.Fatalf("split empty: %v %d", err, len(pieces))
	}
	r := NewReassembler(2, 1024, time.Minute)
	out, done, err := r.Add(fragHeader(0, pieces[0].Frag), pieces[0].Payload)
	if err != nil || !done || len(out) != 0 {
		t.Fatalf("empty reassembly: %v %v %d", err, done, len(out))
	}
}
