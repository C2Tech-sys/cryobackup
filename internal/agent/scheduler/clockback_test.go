package scheduler

import (
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/journal"
	"github.com/c2tech-sys/cryobackup/internal/policy"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// ADR 0043: a run journaled while the clock was ahead, then a clock set right. The rows are what
// the journal returns, newest first in the order they were written.

const ahead = 25 * time.Hour

func clockRow(id string, start time.Time, outcome restic.Outcome) journal.RunRow {
	fin := start.Add(time.Minute)
	var r journal.RunRow
	r.ID, r.Kind, r.StartedAt, r.FinishedAt, r.Outcome = id, restic.KindBackup, start, &fin, outcome
	return r
}

func planRows(now time.Time, sch func(*policy.Schedule), rows ...journal.RunRow) Output {
	in := input()
	in.Now = now
	if sch != nil {
		sch(&in.Policy.Schedule)
	}
	f := FactsFromRuns(rows, in.Policy)
	in.LastSuccess, in.LastAttemptStart, in.Retry = f.LastSuccess, f.LastAttemptStart, f.Retry
	return Plan(in)
}

func TestClockSetBackGivesOneRunThenTheSchedule(t *testing.T) {
	fixed := func(s *policy.Schedule) {
		s.Mode, s.FixedTimes = policy.ModeFixed, []string{t0.Add(-time.Hour).Format("15:04")}
	}
	noCatchup := func(s *policy.Schedule) { s.Catchup = false }
	for _, sc := range []struct {
		name string
		sch  func(*policy.Schedule)
	}{{"interval", nil}, {"interval without catch-up", noCatchup}, {"fixed time", fixed}} {
		for _, first := range []restic.Outcome{restic.OutcomeSuccess, restic.OutcomeFailed} {
			t.Run(sc.name+" after "+string(first), func(t *testing.T) {
				future := clockRow("a", t0.Add(ahead), first)
				if out := planRows(t0, sc.sch, future); out.Action != ActionStart {
					t.Fatalf("after the correction: %s %q until %v, want a start", out.Action, out.Reason, out.NextCheck)
				}
				good := clockRow("b", t0, restic.OutcomeSuccess)
				if out := planRows(t0.Add(2*time.Minute), sc.sch, good, future); out.Action != ActionNone {
					t.Fatalf("after the run that followed: %s %q, want none", out.Action, out.Reason)
				}
				// The run that followed failed: the ordinary retry wait, neither none nor days.
				bad := clockRow("b", t0, restic.OutcomeFailed)
				out := planRows(t0.Add(2*time.Minute), sc.sch, bad, future)
				if out.Reason != ReasonRetryWait || out.NextCheck.Sub(t0) > 3*time.Hour {
					t.Fatalf("after a failed run: %s %q until %v, want the retry wait", out.Action, out.Reason, out.NextCheck)
				}
			})
		}
	}
}

// A time sync that sets the clock back a little (up to policy.ClockTolerance) right after a run is no
// reason for another one: the run is believed, on every schedule, and its retry wait stands.
func TestASmallStepBackMakesNoExtraRun(t *testing.T) {
	fixed := func(s *policy.Schedule) {
		s.Mode, s.FixedTimes = policy.ModeFixed, []string{t0.Format("15:04")}
	}
	for name, sch := range map[string]func(*policy.Schedule){"interval": nil, "fixed time": fixed} {
		for _, back := range []time.Duration{time.Second, 30 * time.Second, policy.ClockTolerance - time.Minute} {
			done := clockRow("a", t0.Add(time.Second), restic.OutcomeSuccess) // finishes a minute later
			for at := t0.Add(time.Minute - back); at.Before(t0.Add(6 * time.Hour)); at = at.Add(20 * time.Second) {
				if out := planRows(at, sch, done); out.Action != ActionNone {
					t.Fatalf("%s, %v back: %s %q at %v", name, back, out.Action, out.Reason, at)
				}
			}
			bad := clockRow("a", t0.Add(time.Second), restic.OutcomeFailed)
			if out := planRows(t0.Add(time.Minute-back), sch, bad); out.Reason != ReasonRetryWait {
				t.Fatalf("%s, %v back after a failure: %s %q", name, back, out.Action, out.Reason)
			}
		}
	}
}

// The waits kept in memory began on the wrong clock too: the startup delay and the jitter must not
// last until the clock catches up. A small step back only makes them that much longer.
func TestWaitsThatBeganAheadAreOver(t *testing.T) {
	in := input()
	in.BootAt = t0.Add(ahead)
	if out := Plan(in); out.Action != ActionStart {
		t.Errorf("booted ahead: %s %q until %v, want a start", out.Action, out.Reason, out.NextCheck)
	}
	in.BootAt = t0.Add(4 * time.Minute)
	if out := Plan(in); out.Reason != ReasonStartupDelay || !out.NextCheck.Equal(t0.Add(6*time.Minute)) {
		t.Errorf("a small step back: %s %q until %v, want the startup delay", out.Action, out.Reason, out.NextCheck)
	}

	in = input()
	in.Policy.Schedule.JitterMinutes = 60
	slot := Plan(in).Decision.SlotStart
	in.Jitter = JitterMemo{Slot: slot, FirstSeen: t0.Add(10 * time.Hour)}
	if out := Plan(in); out.Action != ActionStart && out.NextCheck.After(t0.Add(time.Hour)) {
		t.Errorf("slot first seen ahead: %q until %v, want an hour at most", out.Reason, out.NextCheck)
	}
}

// Only the finish lies ahead: the clock jumped forward during the run and was set back after it.
func TestRetryWaitIsNotCountedFromAFinishAhead(t *testing.T) {
	r := clockRow("a", t0.Add(-time.Minute), restic.OutcomeFailed)
	fin := t0.Add(ahead)
	r.FinishedAt = &fin
	if out := planRows(t0, nil, r); out.Action != ActionStart {
		t.Fatalf("%s %q until %v, want a start", out.Action, out.Reason, out.NextCheck)
	}
}
