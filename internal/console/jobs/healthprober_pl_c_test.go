package jobs

import (
	"context"
	"testing"
	"time"
)

// PL-C item 3 (lab step 12: two cat config lines every minute). The suspect was a tick and a
// ProbeNow probing the storage at once. They do not: both start the storage probe through start(),
// which claims the row's in-flight slot first, so a probe already running is waited for, not
// started twice. The two lines were one probe's two restic runs (maintain, probelog_pl_c_test.go).
// This test pins the guard so a later change cannot turn the suspect into the cause.

// TestPLCTickAndProbeNowShareTheStorageProbe: a tick's storage probe is in flight; ProbeNow joins it
// and the worker is asked once. Without the shared guard CatConfig would run twice at once.
func TestPLCTickAndProbeNowShareTheStorageProbe(t *testing.T) {
	r := newProberRig(t, false)
	be := &countingBackend{Backend: r.be, release: make(chan struct{})}
	r.hp.Backend, r.hp.Holder = be, "console-a"
	if err := r.hp.Run(r.ctx); err != nil {
		t.Fatal(err)
	}
	waitActive(t, be)
	type answer struct {
		ran bool
		err error
	}
	got := make(chan answer, 1)
	go func() {
		ctx, cancel := context.WithTimeout(r.ctx, 20*time.Second)
		defer cancel()
		ran, err := r.hp.ProbeNow(ctx)
		got <- answer{ran, err}
	}()
	time.Sleep(300 * time.Millisecond) // ProbeNow has claimed or joined by now
	close(be.release)
	select {
	case a := <-got:
		if !a.ran || a.err != nil {
			t.Fatalf("ProbeNow = %+v", a)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("ProbeNow did not return")
	}
	r.waitAll(t)
	if n, peak := be.total.Load(), be.peak.Load(); n != 1 || peak != 1 {
		t.Fatalf("the storage was probed %d times (peak %d at once), want one probe shared by the tick and ProbeNow", n, peak)
	}
}

// TestPLCTwoTicksNeverDoubleAProbeInFlight: a tick that finds the previous tick's storage probe
// still running starts none of its own.
func TestPLCTwoTicksNeverDoubleAProbeInFlight(t *testing.T) {
	r := newProberRig(t, false)
	be := &countingBackend{Backend: r.be, release: make(chan struct{})}
	r.hp.Backend, r.hp.Holder = be, "console-a"
	if err := r.hp.Run(r.ctx); err != nil {
		t.Fatal(err)
	}
	waitActive(t, be)
	if err := r.hp.Run(r.ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	close(be.release)
	r.waitAll(t)
	if n := be.total.Load(); n != 1 {
		t.Fatalf("the storage was probed %d times by two ticks, want 1", n)
	}
}
