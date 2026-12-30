package maintain

import (
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
)

// The default stats timeout must leave the device lease and C07's 30 minutes
// alone, and end before the RPC client gives up.
func TestStatsTimeoutFitsTheBounds(t *testing.T) {
	stats := Timeouts{}.withDefaults().Stats
	if stats < 5*time.Minute {
		t.Errorf("stats timeout %v: real repositories of 13 to 33 GB needed up to 110 s, and grow", stats)
	}
	if lease := (&Worker{}).leaseTTL(); schedulerSlotWait+stats+runnerWaitDelay >= lease {
		t.Errorf("slot wait %v + stats %v outlives the shortest device lease %v", schedulerSlotWait, stats, lease)
	}
	if usageRefreshBudget+schedulerSlotWait+stats >= 30*time.Minute {
		t.Errorf("a stats run of %v started at the end of the budget holds the pass past C07's 30 min", stats)
	}
	if c := adminpath.DefaultTimeouts()[adminpath.MethodStats]; stats >= c {
		t.Errorf("stats timeout %v is not under the client's %v", stats, c)
	}
}

// A stats run that times out fails loudly once, then leaves the repository alone
// for 15 to 60 minutes instead of starting over on every pass.
func TestTimedOutUsageRefreshWaitsBeforeTheNextTry(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "stats", SleepMS: 20000, Stdout: "stats_raw_data.json"}}, func(c *Config) {
		c.Timeouts.Stats = 300 * time.Millisecond
	})
	e.onlyDevice(e.esc)
	pass := func(step string, failed, waiting int) {
		t.Helper()
		rep, err := e.w.RunOnce(e.ctx)
		if err != nil || rep.Failed != failed || rep.UsageDeferred != waiting || rep.Sampled != 0 {
			t.Fatalf("%s: report = %+v, %v; want failed %d, waiting %d", step, rep, err, failed, waiting)
		}
		// The job stays an error while the device waits, not only in the pass that timed out.
		if js, err := e.st.GetJobState(e.ctx, SchedulerJob); err != nil || js.LastStatus != "error" || js.LastErrorClass != "internal" {
			t.Fatalf("%s: job state = %+v, %v", step, js, err)
		}
	}
	pass("first try", 1, 0)
	e.clk.Advance(preflightMin - time.Minute)
	pass("before the delay is over", 0, 1)
	if w := e.w; w.deferredByPreflight(e.ctx, e.esc, e.clk.Now()) {
		t.Fatal("the delay after a stats timeout holds back the device's retention too")
	}
	e.clk.Advance(preflightSpan + time.Minute)
	pass("after the delay", 1, 0)
}

// Only a timeout waits: a quick failure is tried again on the next pass.
func TestQuickUsageFailureRetriesOnTheNextPass(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "stats", Exit: 12, Stderr: "exit12_wrong_password_plain.stderr.txt"}}, nil)
	e.onlyDevice(e.esc)
	for i := 1; i <= 2; i++ {
		if rep, err := e.w.RunOnce(e.ctx); err != nil || rep.Failed != 1 || rep.UsageDeferred != 0 {
			t.Fatalf("pass %d: %+v, %v", i, rep, err)
		}
	}
}

// The wait for a slot is bounded by itself and never cuts the run: a refresh
// that gets no slot is deferred without a delay, and one that gets it late
// still has its whole time, so running over it is a timeout, not a deferral.
func TestUsageRefreshSlotWaitIsApartFromTheRun(t *testing.T) {
	old := schedulerSlotWait
	schedulerSlotWait = 600 * time.Millisecond
	t.Cleanup(func() { schedulerSlotWait = old })
	e := newTenv(t, []fakeRule{{Cmd: "stats", SleepMS: 20000, Stdout: "stats_raw_data.json"}}, func(c *Config) {
		c.Timeouts.Stats = 700 * time.Millisecond
	})
	e.onlyDevice(e.esc)
	e.stampAll()
	fill := func() {
		for len(e.w.sem) < cap(e.w.sem) {
			e.w.sem <- struct{}{}
		}
	}
	fill()
	if rep, err := e.w.RunOnce(e.ctx); err != nil || rep.UsageDeferred != 1 || rep.UsageTimedOut != 0 || rep.Failed != 0 {
		t.Fatalf("no slot: %+v, %v", rep, err)
	}
	if timedOut, _ := e.w.usageTimedOut(e.esc, e.clk.Now()); timedOut {
		t.Fatal("a refresh that got no slot is delayed as if it had timed out")
	}
	go func() { time.Sleep(400 * time.Millisecond); <-e.w.sem }()
	start := time.Now()
	rep, err := e.w.RunOnce(e.ctx)
	if _, delayed := e.w.usageTimedOut(e.esc, e.clk.Now()); err != nil || rep.Failed != 1 || rep.UsageDeferred != 0 || !delayed {
		t.Fatalf("a late slot: %+v, %v", rep, err)
	}
	if d := time.Since(start); d < 1100*time.Millisecond {
		t.Fatalf("the slot wait came out of the run's own time: %v", d)
	}
}

// The error outlives the delay: while something else keeps the retry from
// running (a lease, no slot, the pass's bound), the device is still unmeasured.
// A run that ends in time clears it.
func TestTimedOutUsageRefreshStaysAnErrorUntilMeasured(t *testing.T) {
	old := schedulerSlotWait
	schedulerSlotWait = 200 * time.Millisecond
	t.Cleanup(func() { schedulerSlotWait = old })
	e := newTenv(t, []fakeRule{{Cmd: "stats", Stdout: "stats_raw_data.json"}}, nil)
	e.onlyDevice(e.esc)
	e.stampAll()
	e.w.delayUsage(e.esc, e.clk.Now()) // as after a timeout
	e.clk.Advance(preflightMin + preflightSpan)
	pass := func(step, status string, timedOut, sampled int) {
		t.Helper()
		rep, err := e.w.RunOnce(e.ctx)
		js, jerr := e.st.GetJobState(e.ctx, SchedulerJob)
		if err != nil || jerr != nil || js.LastStatus != status || rep.UsageTimedOut != timedOut || rep.Sampled != sampled {
			t.Fatalf("%s: job %q, report %+v, %v, %v", step, js.LastStatus, rep, err, jerr)
		}
	}
	if ok, err := e.w.leaseDeviceAs(e.ctx, e.esc, "another-holder", e.clk.Now()); err != nil || !ok {
		t.Fatal("lease:", ok, err)
	}
	pass("retention holds the device", "error", 1, 0)
	e.w.releaseDeviceAs(e.ctx, e.esc, "another-holder")
	e.w.mu.Lock()
	e.w.retryAfter[e.esc] = e.clk.Now().Add(time.Minute)
	e.w.mu.Unlock()
	pass("a backup is running", "error", 1, 0)
	e.clk.Advance(2 * time.Minute)
	for len(e.w.sem) < cap(e.w.sem) {
		e.w.sem <- struct{}{}
	}
	pass("no slot", "error", 1, 0)
	for len(e.w.sem) > 0 {
		<-e.w.sem
	}
	pass("measured", "ok", 0, 1)
	pass("afterwards", "ok", 0, 0)
}
