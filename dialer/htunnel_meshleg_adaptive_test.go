package dialer

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"phaethon/config"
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

	waitCount("initial", meshLegGetLoopsMin)

	// Backlog hint: the passive side says five batches are queued, so the
	// client must open five loops in total.
	atomic.StoreInt32(&want, 5)
	waitCount("grow to X-N=5", 5)
	if got := atomic.LoadInt64(&served); got < 5 {
		t.Fatalf("served GETs after growth = %d, want >= 5", got)
	}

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
