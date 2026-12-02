package dialer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"phaethon/config"
	"phaethon/frame"
	"phaethon/util"
)

// recvResult is one frame (or error) handed from a GET loop to Recv.
type recvResult struct {
	frameType byte
	payload   []byte
	err       error
}

// htMeshLegTransport is the active side's X-L data leg: plain POST/GET
// requests addressed to the passive link's Seq (docs/plans/
// htunnel-p2p-control-data-planes.md §3.4). There is no HEAD, no channel id,
// no heartbeat and no DELETE: the first request already carries frames, and
// the leg ends when the FSM falls back or the session closes.
type htMeshLegTransport struct {
	proxy      *config.Proxy
	seq        uint16
	generation uint64
	client     *http.Client
	crypto     *util.HTunnelCrypto

	sendSem chan struct{}

	// seqMu serializes X-S allocation so baseSeq is exactly the first sequence
	// of this request set even when several posts start concurrently.
	seqMu   sync.Mutex
	baseSeq uint64

	// nextWriteSeq is link-scoped: it lives on the p2p side and survives this
	// transport's reconnects, so the passive reorder buffer (X-S) keeps
	// advancing instead of seeing a restarted 1.
	nextWriteSeq func() uint64

	ctrlCh chan recvResult
	dataCh chan recvResult
	inbox  *orderedInbox

	// ctx is canceled by Close so in-flight POST/GET requests die with the
	// request set instead of lingering and stealing batches at the server.
	ctx       context.Context
	cancel    context.CancelFunc
	closed    chan struct{}
	closeOnce sync.Once
	failed    atomic.Bool
}

const (
	meshLegGetLoops  = 2
	meshLegPollWait  = 20 * time.Second
	meshLegPostLimit = 10 * time.Second
)

func dialHTMeshLeg(p *config.Proxy, seq uint16, generation uint64, nextWriteSeq func() uint64) (frame.FrameTransport, error) {
	if seq == 0 {
		return nil, fmt.Errorf("htunnel-meshleg: link seq is zero")
	}
	if generation == 0 {
		return nil, fmt.Errorf("htunnel-meshleg: generation is zero")
	}
	if nextWriteSeq == nil {
		return nil, fmt.Errorf("htunnel-meshleg: nextWriteSeq is nil")
	}
	htConfig := config.HTunnel()
	ctx, cancel := context.WithCancel(context.Background())
	t := &htMeshLegTransport{
		proxy:        p,
		seq:          seq,
		generation:   generation,
		client:       sharedHTunnelClient(p),
		crypto:       util.NewHTunnelCrypto(p.Password),
		sendSem:      make(chan struct{}, htConfig.GetPoolSize()),
		nextWriteSeq: nextWriteSeq,
		ctrlCh:       make(chan recvResult, 16),
		dataCh:       make(chan recvResult, 256),
		ctx:          ctx,
		cancel:       cancel,
		closed:       make(chan struct{}),
	}
	// The passive carrier may have survived a previous request set, so its X-B
	// base is unknown: adopt the server's X-B0 anchor, falling back to the first
	// batch when the server does not send one.
	t.inbox = newOrderedInboxFrom(func(b orderedBatch) {
		t.processBatchBody(b.body, b.readSeq)
	}, t.closed, 0)
	for i := 0; i < meshLegGetLoops; i++ {
		go t.recvLoop()
	}
	util.LogModuleInfo("htunnel", "[MESH-LEG] X-L request set started: proxy=%s seq=%d", p.Name, seq)
	return t, nil
}

// IsStreamCarrier reports false: each request is independent, not an ordered
// byte stream.
func (t *htMeshLegTransport) IsStreamCarrier() bool { return false }

func (t *htMeshLegTransport) Send(frameType byte, payload []byte, isControl bool) error {
	return t.sendFrame(frameType, payload)
}

func (t *htMeshLegTransport) SendBatch(frames []frame.Frame) error {
	if len(frames) == 0 {
		return nil
	}
	if len(frames) == 1 {
		return t.sendFrame(frames[0].Type, frames[0].Payload)
	}
	select {
	case <-t.closed:
		return io.ErrClosedPipe
	default:
	}
	var buf bytes.Buffer
	for _, f := range frames {
		if err := frame.WriteFrame(&buf, f.Type, f.Payload); err != nil {
			return err
		}
	}
	t.post(buf.Bytes())
	return nil
}

func (t *htMeshLegTransport) sendFrame(frameType byte, payload []byte) error {
	select {
	case <-t.closed:
		return io.ErrClosedPipe
	default:
	}
	var buf bytes.Buffer
	if err := frame.WriteFrame(&buf, frameType, payload); err != nil {
		return err
	}
	t.post(buf.Bytes())
	return nil
}

// post sends one frame batch asynchronously. writeSeq orders concurrent POSTs
// on the passive side (X-S), exactly like the retired direct carrier.
func (t *htMeshLegTransport) post(plaintext []byte) {
	t.seqMu.Lock()
	seq := t.nextWriteSeq()
	if t.baseSeq == 0 {
		t.baseSeq = seq
	}
	base := t.baseSeq
	t.seqMu.Unlock()

	select {
	case t.sendSem <- struct{}{}:
	case <-t.closed:
		return
	}
	go func() {
		defer func() { <-t.sendSem }()
		if err := t.postBatch(plaintext, seq, base); err != nil {
			util.LogModuleDebug("htunnel", "[MESH-LEG] POST seq=%s/%d failed: %v", t.seq, seq, err)
			t.fail(err)
		}
	}()
}

func (t *htMeshLegTransport) postBatch(plaintext []byte, seq, base uint64) error {
	data := plaintext
	if t.crypto.IsEnabled() {
		data = t.crypto.SealBody(plaintext)
	}
	req, _ := http.NewRequest("POST", t.proxy.URL, bytes.NewReader(data))
	req.Header.Set(HeaderMeshLeg, strconv.Itoa(int(t.seq)))
	req.Header.Set(HeaderMeshLegGen, strconv.FormatUint(t.generation, 10))
	req.Header.Set(HeaderMeshLegGenBase, strconv.FormatUint(base, 10))
	req.Header.Set(HeaderContentSeq, strconv.FormatUint(seq, 10))

	ctx, cancel := context.WithTimeout(t.ctx, meshLegPostLimit)
	defer cancel()
	resp, err := t.client.Do(req.WithContext(ctx))
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode == 410 {
		return io.ErrClosedPipe
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("htunnel-meshleg: post status %d", resp.StatusCode)
	}
	return nil
}

func (t *htMeshLegTransport) recvLoop() {
	readSeq := 0
	for {
		select {
		case <-t.closed:
			return
		default:
		}
		readSeq++
		req, _ := http.NewRequest("GET", t.proxy.URL, nil)
		req.Header.Set(HeaderMeshLeg, strconv.Itoa(int(t.seq)))
		req.Header.Set(HeaderMeshLegGen, strconv.FormatUint(t.generation, 10))
		req.Header.Set(HeaderWaitTime, strconv.Itoa(int(meshLegPollWait.Seconds())))

		ctx, cancel := context.WithTimeout(t.ctx, meshLegPollWait+10*time.Second)
		resp, err := t.client.Do(req.WithContext(ctx))
		if err != nil {
			cancel()
			t.fail(fmt.Errorf("htunnel-meshleg: get fail: %w", err))
			return
		}
		body, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		if resp.StatusCode == 410 {
			t.fail(io.ErrClosedPipe)
			return
		}
		if resp.StatusCode != 200 {
			t.fail(fmt.Errorf("htunnel-meshleg: get status %d", resp.StatusCode))
			return
		}
		// X-B0 anchors the reorder base; it arrives on empty polls too, so the
		// base is known before the first batch of this request set.
		if baseStr := resp.Header.Get(HeaderBatchSeqBase); baseStr != "" {
			if n, perr := strconv.ParseUint(baseStr, 10, 64); perr == nil && n > 0 {
				t.inbox.syncTo(n)
			}
		}
		if len(body) == 0 {
			continue
		}
		if t.crypto.IsEnabled() {
			body, rerr = t.crypto.OpenBody(body)
			if rerr != nil {
				t.fail(fmt.Errorf("htunnel-meshleg: decrypt fail: %w", rerr))
				return
			}
		}
		// Multiple GET loops may complete out of order; X-B restores the
		// server's production order before frames reach the P2P session.
		if seqStr := resp.Header.Get(HeaderBatchSeq); seqStr != "" {
			if n, perr := strconv.ParseUint(seqStr, 10, 64); perr == nil && n > 0 {
				t.inbox.push(n, orderedBatch{body: body, readSeq: readSeq})
				continue
			}
		}
		t.processBatchBody(body, readSeq)
	}
}

func (t *htMeshLegTransport) processBatchBody(body []byte, readSeq int) {
	reader := bytes.NewReader(body)
	for reader.Len() > 0 {
		ft, payload, err := frame.ReadFrame(reader)
		if err != nil {
			t.fail(fmt.Errorf("htunnel-meshleg: parse frame fail: %w", err))
			return
		}
		ch := t.dataCh
		if ft != frame.FrameMeshPacket {
			ch = t.ctrlCh
		}
		pkt := make([]byte, len(payload))
		copy(pkt, payload)
		select {
		case ch <- recvResult{frameType: ft, payload: pkt}:
		case <-t.closed:
			return
		}
	}
}

// fail surfaces one async request failure to Recv, which tells the MESH FSM to
// fall back. GET loops also exit, so the leg never half-lives.
func (t *htMeshLegTransport) fail(err error) {
	if !t.failed.CompareAndSwap(false, true) {
		return
	}
	select {
	case t.ctrlCh <- recvResult{err: err}:
	case <-t.closed:
	}
}

func (t *htMeshLegTransport) Recv() (byte, []byte, error) {
	select {
	case r := <-t.ctrlCh:
		return r.frameType, r.payload, r.err
	default:
	}
	select {
	case <-t.closed:
		return 0, nil, io.ErrClosedPipe
	case r := <-t.ctrlCh:
		return r.frameType, r.payload, r.err
	case r := <-t.dataCh:
		return r.frameType, r.payload, r.err
	}
}

func (t *htMeshLegTransport) Close() error {
	t.closeOnce.Do(func() {
		t.cancel()
		close(t.closed)
	})
	return nil
}
