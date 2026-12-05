package dialer

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"phaethon/config"
	"phaethon/frame"
)

// TestMeshLegGetLoopsAdaptToWant exercises the X-N adaptation end to end over
// real HTTP: a fake passive side answers every GET with the current X-N hint,
// and the dialer's GET set must grow to the hinted concurrency and then retire
// loops one by one back to the floor once the hint drops.
func TestMeshLegGetLoopsAdaptToWant(t *testing.T) {
	var want int32 = 1
	var served int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		atomic.AddInt64(&served, 1)
		// Empty poll: only the X-N hint drives the downlink loop set.
		w.Header().Set(HeaderMeshLegWant, strconv.Itoa(int(atomic.LoadInt32(&want))))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	p := &config.Proxy{Name: "meshleg-adapt-test", Type: "h_tunnel", URL: srv.URL + "/"}
	var ws uint64
	ft, err := dialHTMeshLeg(p, 1, 1, func() uint64 { ws++; return ws })
	if err != nil {
		t.Fatalf("dialHTMeshLeg: %v", err)
	}
	leg := ft.(*htMeshLegTransport)
	defer leg.Close()

	waitCount := func(what string, n int) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if leg.loops.Count() == n {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("%s: loops=%d, want %d", what, leg.loops.Count(), n)
	}

	// Count() is bumped when the controller spawns a loop, before that
	// goroutine's GET reaches the server, so wait for the requests to land.
	waitServed := func(what string, n int64) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if atomic.LoadInt64(&served) >= n {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("%s: served=%d, want >= %d", what, atomic.LoadInt64(&served), n)
	}

	waitCount("initial", meshLegGetLoopsMin)

	// Backlog hint: the passive side says five batches are queued, so the
	// client must open five loops in total.
	atomic.StoreInt32(&want, 5)
	waitCount("grow to X-N=5", 5)
	waitServed("served GETs after growth", 5)

	// Backlog drained: empty polls with X-N=1 retire loops until the floor.
	atomic.StoreInt32(&want, 1)
	waitCount("shrink to floor", meshLegGetLoopsMin)

	// The surviving loop must keep polling so the link can drain later work.
	before := atomic.LoadInt64(&served)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if atomic.LoadInt64(&served) > before {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no GET loop in flight after shrink")
}

// BenchmarkMeshLegAdaptiveDownlink measures the X-N downlink data path end to
// end over real localhost HTTP: the fake passive side advertises a backlog,
// the client opens loops up to the X-N hint, and every GET carries a batch of
// frames that the session drains. b.SetBytes reports the achieved MB/s; the
// log line records how many GET loops the hint actually drove.
func BenchmarkMeshLegAdaptiveDownlink(b *testing.B) {
	b.Run("batch8KB", func(b *testing.B) { benchMeshLegDownlink(b, 8) })
	b.Run("batch64KB", func(b *testing.B) { benchMeshLegDownlink(b, 64) })
}

func benchMeshLegDownlink(b *testing.B, framesPerBatch int) {
	const frameSize = 1024
	total := int64(b.N)
	var remaining int64 = total
	var delivered int64 // bytes
	payload := bytes.Repeat([]byte{0x41}, frameSize)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		send := int64(framesPerBatch)
		if left := atomic.AddInt64(&remaining, -send); left < 0 {
			send += left // only hand out what is actually left
		}
		rem := atomic.LoadInt64(&remaining)
		if rem < 0 {
			rem = 0
		}
		w.Header().Set(HeaderMeshLegWant, strconv.Itoa(int(rem/int64(framesPerBatch))+1))
		if send <= 0 {
			w.WriteHeader(http.StatusOK)
			return
		}
		var buf bytes.Buffer
		for i := int64(0); i < send; i++ {
			_ = frame.WriteFrame(&buf, frame.FrameMeshPacket, payload)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(buf.Bytes())
	}))
	defer srv.Close()

	p := &config.Proxy{Name: "meshleg-bench", Type: "h_tunnel", URL: srv.URL + "/"}
	var ws uint64
	ft, err := dialHTMeshLeg(p, 1, 1, func() uint64 { ws++; return ws })
	if err != nil {
		b.Fatalf("dialHTMeshLeg: %v", err)
	}
	leg := ft.(*htMeshLegTransport)
	defer leg.Close()

	stop := make(chan struct{})
	var maxLoops int32
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			ft, pl, err := leg.Recv()
			if err != nil {
				return
			}
			if ft == frame.FrameMeshPacket {
				atomic.AddInt64(&delivered, int64(len(pl)))
			}
			if n := int32(leg.loops.Count()); n > atomic.LoadInt32(&maxLoops) {
				atomic.StoreInt32(&maxLoops, n)
			}
		}
	}()

	b.SetBytes(frameSize)
	b.ResetTimer()
	deadline := time.Now().Add(60 * time.Second)
	for atomic.LoadInt64(&delivered) < total*frameSize {
		if time.Now().After(deadline) {
			b.Fatalf("timeout: delivered %d/%d bytes", atomic.LoadInt64(&delivered), total*frameSize)
		}
		time.Sleep(200 * time.Microsecond)
	}
	b.StopTimer()
	close(stop)
	b.Logf("frames=%d loops_max=%d", total, atomic.LoadInt32(&maxLoops))
}
