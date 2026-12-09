package e2e

import "sync"

const (
	ReplayWindowSize = 1024
	replayWords      = ReplayWindowSize / 64
)

// ReplayWindow is a sliding-window replay filter. Bit 0 of bits[0] is the
// highest accepted packet number; bit k represents (max - k).
type ReplayWindow struct {
	mu          sync.Mutex
	initialized bool
	max         uint64
	bits        [replayWords]uint64
}

// Accept reports whether pn is fresh, and records it when so. Duplicates and
// packets older than the window are rejected.
func (w *ReplayWindow) Accept(pn uint64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.initialized {
		w.initialized = true
		w.max = pn
		w.bits[0] = 1
		return true
	}
	if pn > w.max {
		shift := pn - w.max
		if shift >= ReplayWindowSize {
			w.bits = [replayWords]uint64{}
		} else {
			w.shiftLeft(shift)
		}
		w.max = pn
		w.bits[0] |= 1
		return true
	}

	diff := w.max - pn
	if diff >= ReplayWindowSize {
		return false
	}
	word := diff / 64
	bit := uint(diff % 64)
	if w.bits[word]&(1<<bit) != 0 {
		return false
	}
	w.bits[word] |= 1 << bit
	return true
}

// shiftLeft moves every recorded bit toward older positions by s, discarding the
// overflow past the window. Caller holds the lock.
func (w *ReplayWindow) shiftLeft(s uint64) {
	wordShift := int(s / 64)
	bitShift := uint(s % 64)
	if wordShift >= replayWords {
		w.bits = [replayWords]uint64{}
		return
	}
	var out [replayWords]uint64
	for i := 0; i < replayWords; i++ {
		src := i - wordShift
		if src < 0 {
			continue
		}
		v := w.bits[src] << bitShift
		if bitShift > 0 && src > 0 {
			v |= w.bits[src-1] >> (64 - bitShift)
		}
		out[i] = v
	}
	w.bits = out
}
