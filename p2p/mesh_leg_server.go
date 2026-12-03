package p2p

import (
	"context"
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

// MeshLegBatch is one GET response batch. Seq is its X-B in production order;
// Base is the request set's first X-B, handed to the client as X-B0; Want is
// the X-N suggestion for how many GETs the client should keep in flight.
type MeshLegBatch struct {
	Frames []frame.Frame
	Seq    uint64
	Base   uint64
	Want   int
}

// MeshLegNext returns the next GET batch for the link's MESH leg. ok=false
// means the link is gone (410); retired=true means a newer request set took over
// while this GET was waiting, so the caller must not deliver the result as data.
// A batch with no frames and ok=true is a poll timeout.
func (m *P2PManager) MeshLegNext(ctx context.Context, seq uint16, gen uint64, wait time.Duration) (MeshLegBatch, bool, bool) {
	c := m.meshLegCarrier(seq)
	if c == nil {
		return MeshLegBatch{}, false, false
	}
	return c.nextBatch(ctx, gen, wait)
}
