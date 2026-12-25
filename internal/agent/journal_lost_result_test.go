package agent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/internal/fakerestic"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// UP-I, second round (ADR 0042): reads that fail now and then, a result the
// journal did not take, and what the console hears.

// slowHeartbeat leaves only the kicks: the agent sends no heartbeat by itself.
func slowHeartbeat(o *Options) { o.heartbeatEvery = time.Hour }

// Reads that fail every other time: the plan's read works, the run's does not.
// That is one failed try per step of the hold, not a loop, and the console hears.
func TestReadsThatFailEveryOtherTimeStartNoLoop(t *testing.T) {
	var on atomic.Bool
	var n atomic.Int64
	h := newHoldRig(t, slowHeartbeat, func(o *Options) {
		o.journalReadFault = func() error {
			if on.Load() && n.Add(1)%2 == 0 {
				return errors.New("disk I/O error")
			}
			return nil
		}
	})
	leases := len(h.fc.leaseRequests())
	given := func() int {
		return strings.Count(h.log.String(), "the backup does not start: the journal cannot be read")
	}
	on.Store(true)
	h.forward(25 * time.Hour)
	for step := 1; step <= 3; step++ {
		waitFor(t, "a try that is given up", holdWait, func() bool { return given() >= step })
		h.ended()
		h.settle()
		if got := given(); got != step {
			t.Fatalf("step %d of the hold: %d tries given up, want one per step", step, got)
		}
		h.forward(time.Duration(1<<(step-1))*time.Minute + time.Second)
	}
	if got := h.ev.with(1014); len(got) != 1 || !strings.Contains(got[0], "cannot be read;") {
		t.Errorf("events = %q, want one 1014 that says read", got)
	}
	if b := h.lastBlocked(); b != api.BlockedJournal {
		t.Errorf("the heartbeat says %q", b)
	}
	if got := len(h.fc.leaseRequests()) - leases; got != 0 {
		t.Errorf("%d leases requested by runs that never started", got)
	}
	on.Store(false)
	h.forward(30 * time.Minute)
	waitFor(t, "the backup after the recovery", holdWait, func() bool { return len(h.fc.closedRuns()) == 2 })
	waitFor(t, "a heartbeat without the reason", holdWait, func() bool { return h.lastBlocked() == "" })
}

// loseAResult lets the due backup run and the journal refuse its result.
func (h *holdRig) loseAResult() {
	h.t.Helper()
	h.breakIt(breakFinishes)
	h.forward(25 * time.Hour)
	h.waitTries("the backup whose result is lost", 1)
	h.want("held", 1)
	if n := len(h.ev.with(1014)); n != 0 {
		h.t.Fatalf("%d events after one failure", n)
	}
}

// A lost result is stored again after a minute, whatever the schedule says is
// due, and no second backup is made for it.
func TestALostResultIsStoredAgain(t *testing.T) {
	for _, mode := range []string{"interval", "fixed", "nocatchup"} {
		t.Run(mode, func(t *testing.T) {
			h := newHoldRig(t)
			h.fc.mu.Lock()
			pol := h.fc.policy
			h.fc.mu.Unlock()
			switch mode {
			case "fixed":
				pol.Policy.Schedule.Mode, pol.Policy.Schedule.FixedTimes = "fixed", []string{"00:00"}
			case "nocatchup":
				pol.Policy.Schedule.Catchup = false
			}
			pol.Version++
			pol.ETag = `"` + strings.Repeat("ab", 32) + `"`
			h.fc.setPolicy(pol)
			if err := h.a.pullPolicy(context.Background()); err != nil {
				t.Fatal(err)
			}
			h.loseAResult()
			h.a.journalSkipped(context.Background(), api.TriggerManual) // an unrelated row that is stored
			h.forward(61 * time.Second)
			waitFor(t, "the event", holdWait, func() bool { return len(h.ev.with(1014)) == 1 })
			waitFor(t, "a heartbeat that says journal", holdWait, func() bool { return h.lastBlocked() == api.BlockedJournal })
			h.heal(breakFinishes)
			h.forward(2*time.Minute + time.Second)
			success := func() (n int) {
				for _, r := range h.fc.closedRuns() {
					if r.Outcome == restic.OutcomeSuccess && r.SnapshotID != "" {
						n++
					}
				}
				return n
			}
			waitFor(t, "the result at the console", holdWait, func() bool { return success() == 2 })
			waitFor(t, "a heartbeat without the reason", holdWait, func() bool { return h.lastBlocked() == "" })
			h.want("the backup is not made again", 1)
			if got := h.ev.with(1010); len(got) != 2 {
				t.Errorf("1010 lines = %q, want one per backup", got)
			}
			if got := len(h.ev.with(1011)) + len(h.ev.with(1013)); got != 0 {
				t.Errorf("%d events of a failed or interrupted backup", got)
			}
		})
	}
}

// Stored at the first try: one failure, no alarm.
func TestALostResultStoredAtTheFirstTryIsNoAlarm(t *testing.T) {
	h := newHoldRig(t)
	h.loseAResult()
	h.heal(breakFinishes)
	h.forward(61 * time.Second)
	waitFor(t, "the result at the console", holdWait, func() bool { return len(h.fc.closedRuns()) == 2 })
	h.want("the backup is not made again", 1)
	if got := h.ev.with(1014); len(got) != 0 {
		t.Errorf("events = %q", got)
	}
}

// A newer backup whose result is stored ends the episode, and takes the older
// result with it.
func TestANewerStoredResultEndsTheEpisode(t *testing.T) {
	h := newHoldRig(t)
	h.loseAResult()
	h.forward(61 * time.Second)
	waitFor(t, "a heartbeat that says journal", holdWait, func() bool { return h.lastBlocked() == api.BlockedJournal })
	h.heal(breakFinishes)
	h.fc.enqueue(command(1, api.CommandBackupNow, ""))
	waitFor(t, "both results at the console", holdWait, func() bool { return len(h.fc.closedRuns()) == 3 })
	waitFor(t, "a heartbeat without the reason", holdWait, func() bool { return h.lastBlocked() == "" })
	h.want("one press", 2)
}

// The service stop tries once more: the next start then finds nothing open.
func TestTheStopStoresALostResult(t *testing.T) {
	h := newHoldRig(t)
	h.loseAResult()
	h.heal(breakFinishes)
	h.r.stop()
	o := fakeOptions(t, h.dir)
	o.eventHook = h.ev.hook
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if got := h.ev.with(1013); len(got) != 0 {
		t.Errorf("the next start found the run open: %q", got)
	}
	rows, err := a.jr.RecentRuns(context.Background(), restic.KindBackup, 5)
	if err != nil || len(rows) != 2 || rows[0].Outcome != restic.OutcomeSuccess {
		t.Errorf("rows = %+v, %v", rows, err)
	}
}

// One lost row and then a pause: nothing will try again, and updates go on.
func TestOneLostRowThenAPauseDoesNotBlockUpdatesForGood(t *testing.T) {
	h := newHoldRig(t)
	h.breakIt(breakInserts)
	h.fc.enqueue(command(1, api.CommandBackupNow, ""))
	h.waitTries("the failing try", 1)
	h.ended()
	h.a.mu.Lock()
	pol := *h.a.pol
	pol.Paused = true
	h.a.pol = &pol
	h.a.mu.Unlock()
	due := func() bool { return updateHost{h.a}.BackupDueWithin(h.a.clock(), 30*time.Minute) }
	if !due() {
		t.Error("the updater may install inside the hold")
	}
	h.forward(61 * time.Second)
	if due() {
		t.Error("the updater waits for a try that never comes")
	}
}

// "cryo-agent check-in" is a process of its own: it looks at the journal itself
// and says what it finds, without an event, and leaves nothing behind.
func TestCheckInSaysThatTheJournalFails(t *testing.T) {
	ok := jFault{"works", "SELECT 1", "SELECT 1"}
	for _, f := range []jFault{ok, breakReads, breakInserts, breakFinishes} {
		t.Run(f.name, func(t *testing.T) {
			fc := newFakeConsole(t)
			fakerestic.Use(t, "backup_ok")
			o := fakeOptions(t, enroll(t, fc))
			ev := &plbEventSink{}
			o.eventHook = ev.hook
			a, err := New(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			journalSQL(t, a, f.breakSQL)
			if err := CheckIn(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			want := api.BlockedJournal
			if f.name == ok.name {
				want = ""
			}
			if hb := fc.heartbeatList(); len(hb) != 1 || hb[0].BackupsBlocked != want {
				t.Errorf("%d heartbeats, the last says %q; want one that says %q", len(hb), hb[len(hb)-1].BackupsBlocked, want)
			}
			if got := ev.with(1014); len(got) != 0 {
				t.Errorf("check-in wrote %q", got)
			}
			journalSQL(t, a, f.healSQL)
			if rows, err := a.jr.RecentRuns(context.Background(), restic.KindBackup, 5); err != nil || len(rows) != 0 {
				t.Errorf("check-in left %+v, %v", rows, err)
			}
		})
	}
}

// The alarm and its end each send a heartbeat at once: with no run and an hour
// between heartbeats nothing else does.
func TestTheAlarmAndItsEndSendAHeartbeat(t *testing.T) {
	h := newHoldRig(t, slowHeartbeat)
	h.breakIt(breakReads)
	waitFor(t, "the heartbeat of the alarm", 30*time.Second, func() bool { return h.lastBlocked() == api.BlockedJournal })
	h.heal(breakReads)
	waitFor(t, "the heartbeat of its end", 30*time.Second, func() bool { return h.lastBlocked() == "" })
	h.want("nothing was due", 0)
}

// The rows can be read, but not whether there is a snapshot (its comparison
// needs a collation that does not exist): that is a failed read like any other.
func TestAFailingSnapshotQueryIsAReadFailure(t *testing.T) {
	a, now, _ := holdAgent(t)
	journalSQL(t, a, `PRAGMA writable_schema=ON;
		UPDATE sqlite_master SET sql = replace(sql, 'snapshot_id     TEXT', 'snapshot_id     TEXT COLLATE nosuch') WHERE name = 'runs';
		PRAGMA schema_version = 99`)
	ctx := context.Background()
	if _, err := a.jr.RecentRuns(ctx, restic.KindBackup, 5); err != nil {
		t.Fatalf("the rows: %v", err)
	}
	if _, err := a.jr.HasSnapshot(ctx); err == nil {
		t.Fatal("the snapshot query works: the test breaks nothing")
	}
	if _, err := a.facts(ctx); err == nil {
		t.Error("facts() reports no error")
	}
	if _, ok := a.plannerInput(ctx, *now); ok {
		t.Error("a backup is planned")
	}
}
