package agent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/internal/fakerestic"
	"github.com/c2tech-sys/cryobackup/internal/agent/journal"
	"github.com/c2tech-sys/cryobackup/internal/agent/scheduler"
	"github.com/c2tech-sys/cryobackup/internal/agent/supervisor"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// PL-T T5 (ADR 0038): an interrupted backup writes Event Log 1013, a warning, once.

const (
	pltInterrupted = "warning 1013 backup interrupted: interrupted"
	pltAbandoned   = "warning 1013 backup interrupted: abandoned"
)

// pltNoPath fails a test when an event line could carry a path.
func pltNoPath(t *testing.T, lines []string) {
	t.Helper()
	for _, l := range lines {
		if strings.ContainsAny(l, `\/`) {
			t.Errorf("event carries a path: %q", l)
		}
	}
}

// A service stop while restic runs: the run is closed as interrupted by the stopping process,
// which writes the one 1013; no 1010, 1011 or 1012.
func TestServiceStopWritesOneBackupInterruptedEvent(t *testing.T) {
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	fakerestic.Use(t, "hang_graceful")
	o := fakeOptions(t, dir)
	sink := &plbEventSink{}
	o.eventHook = sink.hook
	r := start(t, o)
	waitFor(t, "the open run at the console", 30*time.Second, func() bool {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		return len(fc.runOrder) == 1
	})
	r.stop()

	if got := sink.with(1013); len(got) != 1 || got[0] != pltInterrupted {
		t.Fatalf("Event Log 1013 lines = %q, want exactly %q", got, pltInterrupted)
	}
	pltNoPath(t, sink.with(1013))
	for _, id := range []uint32{1010, 1011, 1012} {
		if got := sink.with(id); len(got) != 0 {
			t.Errorf("a stopped backup wrote %d: %q", id, got)
		}
	}
	// The next start finds the run closed and writes nothing more.
	o2 := fakeOptions(t, dir)
	sink2 := &plbEventSink{}
	o2.eventHook = sink2.hook
	a, err := New(context.Background(), o2)
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	if got := sink2.with(1013); len(got) != 0 {
		t.Errorf("the next start wrote 1013 for a run the stop had closed: %q", got)
	}
}

// A backup the console cancels is somebody's request: no event.
func TestCancelledBackupWritesNoBackupInterruptedEvent(t *testing.T) {
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	fakerestic.Use(t, "hang_graceful")
	o := fakeOptions(t, dir)
	sink := &plbEventSink{}
	o.eventHook = sink.hook
	r := start(t, o)
	waitFor(t, "the open run at the console", 30*time.Second, func() bool {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		return len(fc.runOrder) == 1
	})
	fc.enqueue(command(1, api.CommandCancel, ""))
	waitFor(t, "the cancelled run", 30*time.Second, func() bool { return len(fc.closedRuns()) == 1 })
	if run := fc.closedRuns()[0]; run.Outcome != restic.OutcomeCancelled {
		t.Fatalf("run = %+v, want cancelled", run)
	}
	// The retry waits out its backoff; stop before it matters.
	r.stop()
	if got := sink.with(1013); len(got) != 0 {
		t.Errorf("a cancelled backup wrote 1013: %q", got)
	}
}

// The stopping process could not close the run in the journal: it writes no 1013, and the
// next start, which closes the run, writes the one.
func TestBackupInterruptedLeftToTheNextStartWhenTheJournalCannotCloseIt(t *testing.T) {
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	fakerestic.Use(t, "hang_graceful")
	o := fakeOptions(t, dir)
	sink := &plbEventSink{}
	o.eventHook = sink.hook
	r := start(t, o)
	waitFor(t, "the open run at the console", 30*time.Second, func() bool {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		return len(fc.runOrder) == 1
	})
	_ = r.a.jr.Close() // every journal write fails from here on
	r.stop()
	if got := sink.with(1013); len(got) != 0 {
		t.Fatalf("the stopping process wrote %q although it could not close the run", got)
	}

	o2 := fakeOptions(t, dir)
	o2.eventHook = sink.hook
	a, err := New(context.Background(), o2) // closes the run the stop left open
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	if got := sink.with(1013); len(got) != 1 || got[0] != pltAbandoned {
		t.Errorf("Event Log 1013 lines after the next start = %q, want exactly %q", got, pltAbandoned)
	}
}

// A backup run the next start finds open and closes writes the one 1013: abandoned when the
// previous process left no stop marker (a power cut), interrupted when it did.
func TestStartClosedBackupWritesBackupInterrupted(t *testing.T) {
	for _, c := range []struct {
		name   string
		marker bool
		want   string
	}{
		{"no stop marker", false, pltAbandoned},
		{"stop marker", true, pltInterrupted},
	} {
		t.Run(c.name, func(t *testing.T) {
			var calls atomic.Int32
			o, sink := plbOptions(t, &calls, 0)
			plbSeed(t, o.StateDir, map[string]restic.Kind{plbBackupID: restic.KindBackup}, nil)
			if c.marker {
				plfSetKV(t, o.StateDir, journal.KVStopMarker, "2026-12-17T10:00:00Z")
			}
			run := start(t, o)
			waitFor(t, "the unlock", 20*time.Second, func() bool { return calls.Load() >= 1 })
			run.stop()
			if got := sink.with(1013); len(got) != 1 || got[0] != c.want {
				t.Errorf("Event Log 1013 lines = %q, want exactly %q", got, c.want)
			}
			pltNoPath(t, sink.with(1013))
			if got := sink.with(1021); len(got) != 0 {
				t.Errorf("a backup wrote 1021: %q", got)
			}
		})
	}
}

// The stop cancels the planner's journal read before the agent is marked as stopping: that must
// not read as "never backed up, due now" and start a backup (with a 1013 of its own).
func TestNothingIsPlannedOnceTheStopIsRequested(t *testing.T) {
	var calls atomic.Int32
	o, _ := plbOptions(t, &calls, 0)
	plbSeed(t, o.StateDir, map[string]restic.Kind{plbBackupID: restic.KindBackup}, nil)
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.sched = &scheduler.Loop{} // as Run does before it plans
	a.sched.Init()
	in, ok := a.plannerInput(context.Background(), time.Now())
	if out := scheduler.Plan(in); !ok || out.Action != scheduler.ActionNone || out.Reason != scheduler.ReasonRetryWait {
		t.Fatalf("before the stop: planned %v, %v (%s), want to wait for the retry", ok, out.Action, out.Reason)
	}
	ctx, stop := context.WithCancel(context.Background())
	stop()
	if in, ok := a.plannerInput(ctx, time.Now()); ok {
		out := scheduler.Plan(in)
		t.Errorf("after the stop was requested the planner still ran: %v (%s)", out.Action, out.Reason)
	}
}

// A backup stopped before its restic child existed: interrupted by the service stop it writes
// the one 1013 (whether it waited for the console after a resume, for its start lease, or the
// supervisor was still checking the binary); cancelled by the agent's own rule it writes none.
func TestBackupStoppedBeforeResticWritesBackupInterruptedOnlyWhenInterrupted(t *testing.T) {
	// run is runBackup on a context ended with cause. A fresh supervisor has not verified the
	// binary yet, so the stop reaches it as ErrCancelledBeforeStart.
	run := func(t *testing.T, cause error, out scheduler.Output, closeJournal bool) []string {
		t.Helper()
		fc := newFakeConsole(t)
		dir := enroll(t, fc)
		fakerestic.Use(t, "backup_ok")
		o := fakeOptions(t, dir)
		sink := &plbEventSink{}
		o.eventHook = sink.hook
		a, err := New(context.Background(), o)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(a.Close)
		a.sup = supervisor.New()
		if closeJournal {
			_ = a.jr.Close()
		}
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(cause)
		a.runBackup(ctx, plbBackupID, out)
		return sink.with(1013)
	}
	stop, cancelCmd := supervisor.ErrServiceStop, errors.New("cancel command")
	scheduled := scheduler.Output{Action: scheduler.ActionStart, Trigger: api.TriggerSchedule}
	resumed := scheduler.Output{Action: scheduler.ActionStart, Trigger: api.TriggerSchedule, Resume: true}
	manual := scheduler.Output{Action: scheduler.ActionStart, Trigger: api.TriggerManual}
	for _, c := range []struct {
		name  string
		cause error
		out   scheduler.Output
		want  bool
	}{
		{"start lease, service stop", stop, scheduled, true},
		{"start lease, cancelled", cancelCmd, scheduled, false},
		{"network wait after a resume, service stop", stop, resumed, true},
		{"network wait after a resume, cancelled", cancelCmd, resumed, false},
		{"binary check, service stop", stop, manual, true},
		{"binary check, cancelled", cancelCmd, manual, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := run(t, c.cause, c.out, false)
			switch {
			case c.want && (len(got) != 1 || got[0] != pltInterrupted):
				t.Errorf("Event Log 1013 lines = %q, want exactly %q", got, pltInterrupted)
			case !c.want && len(got) != 0:
				t.Errorf("a cancelled backup wrote 1013: %q", got)
			}
		})
	}
	// Before restic there is no open run when the journal cannot take the closed one, so no
	// start would write the event: it is written now. Once for the run, not twice.
	t.Run("start lease, service stop, journal closed", func(t *testing.T) {
		if got := run(t, stop, scheduled, true); len(got) != 1 {
			t.Errorf("Event Log 1013 lines = %q, want exactly one", got)
		}
	})
}
