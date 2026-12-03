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

	// loops sizes the downlink GET set from the passive side's X-N hint.
	loops *meshLegLoopController

	// ctx is canceled by Close so in-flight POST/GET requests die with the
	// request set instead of lingering and stealing batches at the server.
	ctx       context.Context
	cancel    context.CancelFunc
	closed    chan struct{}
	closeOnce sync.Once
	failed    atomic.Bool
}

const (
	// meshLegGetLoopsMin is the floor for downlink GET loops. One loop always
	// waits so a burst is picked up within one RTT; the server's X-N hint
	// raises the count from here.
	meshLegGetLoopsMin = 1
	meshLegPollWait    = 20 * time.Second
	meshLegPostLimit   = 10 * time.Second
)

// meshLegLoopController sizes the downlink GET set from the server's X-N
// hint. Growth is immediate (the hint counts batches that are already queued,
// so opening exactly that many loops cannot overshoot), while shrinking only
// happens when a loop's poll expires empty — the passive side's explicit
// "nothing to send" signal. A batch response never shrinks the set, which is
// what keeps busy links from oscillating.
type meshLegLoopController struct {
	mu    sync.Mutex
	count int
	max   int
}

func newMeshLegLoopController(max int) *meshLegLoopController {
	if max < meshLegGetLoopsMin {
		max = meshLegGetLoopsMin
	}
	return &meshLegLoopController{max: max}
}

// Grow returns how many loops to spawn to reach want (clamped to max).
func (c *meshLegLoopController) Grow(want int) int {
	if want <= 0 {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if want > c.max {
		want = c.max
	}
	if want <= c.count {
		return 0
	}
	n := want - c.count
	c.count = want
	return n
}

// Shrink retires the calling loop when the hint is below the running count.
// At least one loop always remains. It returns true when the caller must exit
// (the count is already decremented), false when it should keep polling.
func (c *meshLegLoopController) Shrink(want int) bool {
	if want <= 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.count <= meshLegGetLoopsMin || want >= c.count {
		return false
	}
	c.count--
	return true
}

// Leave accounts for a loop that exits for a reason other than Shrink.
func (c *meshLegLoopController) Leave() {
	c.mu.Lock()
	if c.count > 0 {
		c.count--
	}
	c.mu.Unlock()
}

// Count returns the current loop count.
func (c *meshLegLoopController) Count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}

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
	t.loops = newMeshLegLoopController(htConfig.GetPoolSize())
	t.growGetLoops(meshLegGetLoopsMin)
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
	// accounted is set when this loop already decremented the controller
	// (Shrink); every other exit path must release its slot here.
	accounted := false
	defer func() {
		if !accounted {
			t.loops.Leave()
		}
	}()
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
		want := meshLegWantFromHeader(resp.Header.Get(HeaderMeshLegWant))
		if len(body) == 0 {
			// An empty poll is the passive side's explicit "nothing to send",
			// so it is the only place a loop may retire. A batch response must
			// never shrink the set or a busy link would oscillate.
			if t.loops.Shrink(want) {
				util.LogModuleInfo("htunnel", "[MESH-LEG] GET loops shrink -> %d (X-N=%d proxy=%s)",
					t.loops.Count(), want, t.proxy.Name)
				accounted = true
				return
			}
			t.growGetLoops(want)
			continue
		}
		t.growGetLoops(want)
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

// growGetLoops spawns the GET loops the controller asks for.
func (t *htMeshLegTransport) growGetLoops(want int) {
	n := t.loops.Grow(want)
	if n > 0 {
		util.LogModuleInfo("htunnel", "[MESH-LEG] GET loops grow +%d -> %d (X-N=%d proxy=%s)",
			n, t.loops.Count(), want, t.proxy.Name)
	}
	for i := 0; i < n; i++ {
		go t.recvLoop()
	}
}

// meshLegWantFromHeader parses X-N. 0 means absent or malformed, which
// disables adaptation so an old passive side keeps the minimal loop count.
func meshLegWantFromHeader(v string) int {
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0
	}
	return n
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
