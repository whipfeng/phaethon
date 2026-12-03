package dialer

import "testing"

func TestMeshLegLoopControllerGrowAndShrink(t *testing.T) {
	c := newMeshLegLoopController(8)

	if n := c.Grow(meshLegGetLoopsMin); n != meshLegGetLoopsMin {
		t.Fatalf("initial grow = %d, want %d", n, meshLegGetLoopsMin)
	}
	if got := c.Count(); got != 1 {
		t.Fatalf("count = %d, want 1", got)
	}

	// Growth is immediate and additive up to the hint.
	if n := c.Grow(4); n != 3 {
		t.Fatalf("grow to 4 = %d, want 3", n)
	}
	if got := c.Count(); got != 4 {
		t.Fatalf("count = %d, want 4", got)
	}
	// A lower hint never shrinks (only empty polls do).
	if n := c.Grow(2); n != 0 {
		t.Fatalf("grow to 2 = %d, want 0", n)
	}
	// The hint is clamped to the client's pool size.
	if n := c.Grow(99); n != 4 {
		t.Fatalf("grow to 99 = %d, want 4 (max 8)", n)
	}
	if got := c.Count(); got != 8 {
		t.Fatalf("count = %d, want 8", got)
	}

	// Shrink is refused while the hint still covers the running count.
	if c.Shrink(8) {
		t.Fatal("shrink at want==count must be refused")
	}
	if !c.Shrink(1) {
		t.Fatal("shrink at want<count must be accepted")
	}
	if got := c.Count(); got != 7 {
		t.Fatalf("count = %d, want 7", got)
	}
	// No hint: no adaptation in either direction.
	if c.Shrink(0) {
		t.Fatal("shrink without hint must be refused")
	}
	if n := c.Grow(0); n != 0 {
		t.Fatalf("grow without hint = %d, want 0", n)
	}

	// One loop always remains.
	for c.Shrink(1) {
	}
	if got := c.Count(); got != meshLegGetLoopsMin {
		t.Fatalf("floor count = %d, want %d", got, meshLegGetLoopsMin)
	}
	if c.Shrink(1) {
		t.Fatal("shrink below the floor must be refused")
	}
}

func TestMeshLegLoopControllerLeave(t *testing.T) {
	c := newMeshLegLoopController(4)
	c.Grow(3)
	c.Leave()
	if got := c.Count(); got != 2 {
		t.Fatalf("count after leave = %d, want 2", got)
	}
	// Leave never goes negative.
	c.Leave()
	c.Leave()
	if got := c.Count(); got != 0 {
		t.Fatalf("count after extra leaves = %d, want 0", got)
	}
}

func TestMeshLegWantFromHeader(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
	}{
		{"", 0},
		{"0", 0},
		{"-3", 0},
		{"abc", 0},
		{"1", 1},
		{"7", 7},
	} {
		if got := meshLegWantFromHeader(tc.in); got != tc.want {
			t.Fatalf("meshLegWantFromHeader(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
