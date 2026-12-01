package p2p

import (
	"testing"
	"time"
)

func testPMTUTimings() pmtuTimings {
	return pmtuTimings{
		probeTimeout:    10 * time.Millisecond,
		resumeAfterFail: 50 * time.Millisecond,
		fullRescan:      time.Second,
		maxRetries:      3,
		granularity:     8,
	}
}

// drive runs the prober against a synthetic path whose MTU is pathMTU: any probe
// at candidate <= pathMTU is acked, anything larger times out. It returns the
// list of candidates actually sent until the cycle converges.
func drive(t *testing.T, p *pmtuProber, pathMTU uint16, now *time.Time, maxSteps int) []uint16 {
	t.Helper()
	var sends []uint16
	for i := 0; i < maxSteps; i++ {
		a := p.Tick(*now)
		if a.send {
			sends = append(sends, a.candidate)
			if a.candidate <= pathMTU {
				if !p.OnAck(*now, a.seq) {
					t.Fatalf("OnAck rejected in-flight seq %d", a.seq)
				}
				*now = now.Add(time.Millisecond)
			} else {
				*now = now.Add(p.timings.probeTimeout)
			}
			continue
		}
		if p.searchDone {
			return sends
		}
		*now = now.Add(p.timings.probeTimeout)
	}
	t.Fatalf("prober did not converge within %d steps", maxSteps)
	return nil
}

func TestPMTUProberInitialState(t *testing.T) {
	p := newPMTUProber(0, testPMTUTimings())
	if p.Confirmed() != pmtuBaseline {
		t.Fatalf("initial confirmed = %d, want %d", p.Confirmed(), pmtuBaseline)
	}
	p.SetEnabled(true)
	now := time.Unix(0, 0)
	a := p.Tick(now)
	if !a.send || a.candidate != 1400 {
		t.Fatalf("first probe = %+v, want candidate 1400", a)
	}
}

func TestPMTUProberGrowsToCeiling(t *testing.T) {
	p := newPMTUProber(0, testPMTUTimings())
	p.SetEnabled(true)
	now := time.Unix(0, 0)
	drive(t, p, 1500, &now, 200)
	if p.Confirmed() != 1500 {
		t.Fatalf("confirmed = %d on a 1500 path, want 1500", p.Confirmed())
	}
}

func TestPMTUProberNarrowsToPath(t *testing.T) {
	cases := []struct {
		pathMTU uint16
		lo, hi  uint16
	}{
		{1300, 1292, 1300},
		{1288, 1280, 1288},
		{1420, 1412, 1420},
	}
	for _, tc := range cases {
		p := newPMTUProber(0, testPMTUTimings())
		p.SetEnabled(true)
		now := time.Unix(0, 0)
		drive(t, p, tc.pathMTU, &now, 400)
		got := p.Confirmed()
		if got < tc.lo || got > tc.hi {
			t.Fatalf("path %d: confirmed = %d, want in [%d,%d]", tc.pathMTU, got, tc.lo, tc.hi)
		}
		if got > tc.pathMTU {
			t.Fatalf("path %d: confirmed %d exceeds the real path", tc.pathMTU, got)
		}
	}
}

func TestPMTUProberCeilingCapsProbe(t *testing.T) {
	p := newPMTUProber(1280, testPMTUTimings())
	p.SetEnabled(true)
	now := time.Unix(0, 0)
	sends := drive(t, p, 1500, &now, 200)
	for _, c := range sends {
		if c > 1280 {
			t.Fatalf("probed %d above declared ceiling 1280", c)
		}
	}
	if p.Confirmed() != 1280 {
		t.Fatalf("confirmed = %d, want 1280 (declared cap on a wide path)", p.Confirmed())
	}
}

func TestPMTUProberRetriesBeforeFailing(t *testing.T) {
	p := newPMTUProber(0, testPMTUTimings())
	p.SetEnabled(true)
	now := time.Unix(0, 0)
	// Path below 1400: the first candidate must be retried maxRetries times.
	var firstRun int
	for i := 0; i < 40; i++ {
		a := p.Tick(now)
		if a.send {
			if a.candidate == 1400 {
				firstRun++
			} else {
				break
			}
			now = now.Add(p.timings.probeTimeout) // always time out
			continue
		}
		now = now.Add(p.timings.probeTimeout)
	}
	if firstRun != p.timings.maxRetries {
		t.Fatalf("candidate 1400 sent %d times, want %d", firstRun, p.timings.maxRetries)
	}
}

func TestPMTUProberEventResets(t *testing.T) {
	p := newPMTUProber(0, testPMTUTimings())
	p.SetEnabled(true)
	now := time.Unix(0, 0)
	drive(t, p, 1500, &now, 200)
	if p.Confirmed() != 1500 {
		t.Fatalf("precondition: confirmed = %d, want 1500", p.Confirmed())
	}
	p.Event(now)
	if p.Confirmed() != pmtuBaseline {
		t.Fatalf("after Event confirmed = %d, want baseline %d", p.Confirmed(), pmtuBaseline)
	}
	if p.searchDone {
		t.Fatalf("Event must restart the search (searchDone still true)")
	}
}

func TestPMTUProberPeriodicRescanDetectsShrink(t *testing.T) {
	p := newPMTUProber(0, testPMTUTimings())
	p.SetEnabled(true)
	now := time.Unix(0, 0)
	drive(t, p, 1500, &now, 200)
	if p.Confirmed() != 1500 {
		t.Fatalf("precondition: confirmed = %d, want 1500", p.Confirmed())
	}
	// Path shrinks to 1300; wait until the full-rescan timer is due.
	now = now.Add(p.timings.fullRescan + time.Millisecond)
	drive(t, p, 1300, &now, 400)
	got := p.Confirmed()
	if got > 1300 {
		t.Fatalf("after shrink rescan confirmed = %d, still above the new path 1300", got)
	}
	if got < 1292 {
		t.Fatalf("after shrink rescan confirmed = %d, want close to 1300", got)
	}
}

func TestPMTUProberDisabledDoesNothing(t *testing.T) {
	p := newPMTUProber(0, testPMTUTimings())
	now := time.Unix(0, 0)
	if a := p.Tick(now); a.send {
		t.Fatalf("disabled prober sent a probe: %+v", a)
	}
	if p.Confirmed() != pmtuBaseline {
		t.Fatalf("disabled prober confirmed = %d, want baseline", p.Confirmed())
	}
}

func TestPMTUProberStaleAckIgnored(t *testing.T) {
	p := newPMTUProber(0, testPMTUTimings())
	p.SetEnabled(true)
	now := time.Unix(0, 0)
	a := p.Tick(now)
	if !a.send {
		t.Fatal("expected a probe")
	}
	if p.OnAck(now, a.seq+999) {
		t.Fatal("stale ack applied")
	}
	if p.Confirmed() != pmtuBaseline {
		t.Fatalf("stale ack changed confirmed to %d", p.Confirmed())
	}
	if !p.OnAck(now, a.seq) {
		t.Fatal("valid ack rejected")
	}
	if p.Confirmed() != a.candidate {
		t.Fatalf("confirmed = %d, want %d", p.Confirmed(), a.candidate)
	}
}
