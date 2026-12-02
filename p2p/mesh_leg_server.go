package p2p

import (
	"time"

	"phaethon/frame"
)

// PeerBySeq returns the peer whose local link Seq matches, or nil.
func (m *P2PManager) PeerBySeq(seq uint16) *Peer {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.peers {
		if p.Seq == seq {
			return p
		}
	}
	return nil
}

// meshLegCarrier resolves the passive MESH leg endpoint for a link Seq. The
// carrier is created lazily on the first X-L request, so a link that never
// gets one pays nothing.
func (m *P2PManager) meshLegCarrier(seq uint16) *passiveMeshLegCarrier {
	p := m.PeerBySeq(seq)
	if p == nil {
		return nil
	}
	p.transportMu.Lock()
	leg := p.meshLeg
	p.transportMu.Unlock()
	if leg == nil || leg.active {
		// Only the passive side serves X-L; an active link's carrier is its
		// own outbound request set and must never be replaced by a request.
		return nil
	}
	leg.touch()
	return leg.EnsurePassiveCarrier()
}

// MeshLegPush delivers one POST batch to the link's passive MESH leg. writeSeq
// is the client's X-S write order; 0 means unordered. generation is the client's
// X-G request-set generation and genBase its first X-S. Returns false when no
// link with that Seq exists.
func (m *P2PManager) MeshLegPush(seq uint16, writeSeq, generation, genBase uint64, frames []frame.Frame) bool {
	c := m.meshLegCarrier(seq)
	if c == nil {
		return false
	}
	return c.PushBatch(writeSeq, generation, genBase, frames) == nil
}

// MeshLegNext returns the next GET batch for the link's MESH leg. ok=false
// means the link is gone (410); a nil batch with ok=true is a poll timeout (the
// caller answers 200 with an empty body so the client GET loop continues).
func (m *P2PManager) MeshLegNext(seq uint16, wait time.Duration, maxBytes int) ([]frame.Frame, uint64, bool) {
	c := m.meshLegCarrier(seq)
	if c == nil {
		return nil, 0, false
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()

	var frames []frame.Frame
	select {
	case f, open := <-c.out:
		if !open {
			return nil, 0, false
		}
		frames = append(frames, f)
	case <-timer.C:
		return nil, 0, true
	case <-c.closed:
		return nil, 0, false
	}

	size := 3 + len(frames[0].Payload)
drain:
	for size < maxBytes {
		select {
		case f := <-c.out:
			frames = append(frames, f)
			size += 3 + len(f.Payload)
		default:
			break drain
		}
	}
	return frames, c.nextDispatchSeq(), true
}
