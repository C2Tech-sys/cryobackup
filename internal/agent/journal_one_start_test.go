package agent

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/internal/fakerestic"
	"github.com/c2tech-sys/cryobackup/internal/agent/scheduler"
	"github.com/c2tech-sys/cryobackup/internal/agent/updater"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// UP-I, third round (ADR 0042): a result that can never be stored, on a journal
// that takes everything else.

// Results are refused; rows, and ProbeRun with its row "probe", are not.
var (
	breakOneResult = jFault{"one result", "CREATE TRIGGER upi_one BEFORE UPDATE OF finished_at ON runs WHEN OLD.rowid = 2 BEGIN SELECT RAISE(ABORT, 'bad page'); END",
		"DROP TRIGGER upi_one"}
	breakAllResults = jFault{"every result", "CREATE TRIGGER upi_all BEFORE UPDATE OF finished_at ON runs WHEN OLD.id <> 'probe' BEGIN SELECT RAISE(ABORT, 'bad page'); END",
		"DROP TRIGGER upi_all"}
)

// dayRig is an agent that does not run: the test is its scheduler and its
// clock, so days pass in seconds.
type dayRig struct {
	t      *testing.T
	a      *Agent
	now    *time.Time
	ev     *plbEventSink
	starts []time.Time
	steps  map[time.Time]int // scheduled starts by the end of the ladder step they fell in
}

// newDayRig returns the rig after one good backup, with the next one due.
func newDayRig(t *testing.T) *dayRig {
	t.Helper()
	a, now, ev := holdAgent(t)
	a.baseCtx = context.Background()
	d := &dayRig{t: t, a: a, now: now, ev: ev, steps: map[time.Time]int{}}
	d.tick()
	if len(d.starts) != 1 || len(ev.with(1010)) != 1 {
		t.Fatalf("the first backup: %d starts, events %q", len(d.starts), ev.with(1010))
	}
	d.starts, d.steps = nil, map[time.Time]int{}
	*now = now.Add(25 * time.Hour)
	return d
}

// tick is one look of the scheduler, repeated as long as it starts something:
// the end of every run asks for the next look at once.
func (d *dayRig) tick() {
	d.t.Helper()
	ctx := context.Background()
	for n := 0; ; n++ {
		if n > 5 {
			d.t.Fatalf("backup after backup at %v", *d.now)
		}
		d.a.retryLostResults(ctx, *d.now)
		in, ok := d.a.plannerInput(ctx, *d.now)
		if !ok {
			return
		}
		out := scheduler.Plan(in)
		if out.Action != scheduler.ActionStart {
			return
		}
		d.starts = append(d.starts, *d.now)
		d.steps[d.a.jhold.notBefore]++
		d.a.startBackup(ctx, out)
		d.a.runWG.Wait()
	}
}

// pass lets time go by, one look per minute.
func (d *dayRig) pass(span time.Duration, each func()) {
	d.t.Helper()
	for end := d.now.Add(span); d.now.Before(end); {
		*d.now = d.now.Add(time.Minute)
		d.tick()
		if each != nil {
			each()
		}
	}
}

// Every result is lost: one backup per step of the ladder, never two, and the
// alarm stays on. The journal takes the probe and the rows all the while.
func TestEveryResultLostIsOneBackupPerStep(t *testing.T) {
	d := newDayRig(t)
	journalSQL(t, d.a, breakAllResults.breakSQL)
	fakerestic.Use(t, "exit_unknown") // quick: no snapshot list afterwards
	d.tick()
	if len(d.starts) != 1 || !d.a.journalHeld(*d.now) {
		t.Fatalf("%d starts, held %v; want one lost result and a hold", len(d.starts), d.a.journalHeld(*d.now))
	}
	d.pass(2*time.Minute, nil)
	d.pass(30*time.Hour, func() {
		if b := d.a.backupsBlocked(); b != api.BlockedJournal {
			t.Fatalf("the heartbeat says %q at %v", b, *d.now)
		}
		if !d.a.journalStopsUpdate(*d.now) || d.now.Minute() == 0 && !(updateHost{d.a}).BackupDueWithin(*d.now, updater.BeforeBackup) {
			t.Fatalf("an update may be installed at %v", *d.now)
		}
	})
	for end, n := range d.steps {
		if n > 1 {
			t.Errorf("%d backups in the step that ends at %v", n, end)
		}
	}
	// 1, 2, 4, 8 and 16 minutes, then every 30: about 64 steps in 30 hours.
	if n := len(d.starts); n < 55 || n > 66 {
		t.Errorf("%d backups in 30 hours, want one per step", n)
	}
	for i := 7; i < len(d.starts); i++ {
		if gap := d.starts[i].Sub(d.starts[i-1]); gap < journalHoldMax {
			t.Errorf("backups %d and %d are %v apart", i-1, i, gap)
		}
	}
	if got := d.ev.with(1014); len(got) != 1 {
		t.Errorf("1014 lines = %q, want one", got)
	}

	// Repaired: every result is stored once, under its own run.
	journalSQL(t, d.a, breakAllResults.healSQL)
	runs := len(d.starts)
	d.pass(31*time.Minute, nil)
	if d.a.jhold.bad != 0 || d.a.backupsBlocked() != "" {
		t.Errorf("the repair did not end the episode: %+v", d.a.jhold)
	}
	rows, err := d.a.jr.RecentRuns(context.Background(), restic.KindBackup, 500)
	if err != nil {
		t.Fatal(err)
	}
	closed := 0
	for _, r := range rows {
		if r.FinishedAt != nil {
			closed++
		}
	}
	if want := 1 + len(d.starts); closed != want || len(rows) != want {
		t.Errorf("%d rows, %d closed, want %d", len(rows), closed, want)
	}
	if got := len(d.ev.with(1011)); got < runs || got != len(d.starts) {
		t.Errorf("%d events for %d failed backups", got, len(d.starts))
	}
}

// One bad row: the next due backup starts by itself after the first failed try,
// its stored result ends the alarm, and the days after are ordinary.
func TestOneResultThatIsNeverStoredDoesNotStopTheBackups(t *testing.T) {
	d := newDayRig(t)
	journalSQL(t, d.a, breakOneResult.breakSQL)
	d.tick()
	if len(d.starts) != 1 || !d.a.journalHeld(*d.now) {
		rows, err := d.a.jr.RecentRuns(context.Background(), restic.KindBackup, 5)
		for _, r := range rows {
			t.Logf("run %s finished %v: %s %s %s", r.ID, r.FinishedAt, r.Outcome, r.ErrorClass, r.DeferredReason)
		}
		t.Fatalf("%d starts, held %v (rows: %v); want one lost result and a hold", len(d.starts), d.a.journalHeld(*d.now), err)
	}
	d.pass(3*24*time.Hour, nil)
	if n := len(d.starts); n < 4 || n > 5 {
		t.Errorf("%d backups in three days (%v), want the lost one, its repeat and one a day", n, d.starts)
	}
	if len(d.starts) > 1 && d.starts[1].Sub(d.starts[0]) > 3*time.Minute {
		t.Errorf("the backups resumed after %v", d.starts[1].Sub(d.starts[0]))
	}
	if d.a.jhold.bad != 0 || d.a.backupsBlocked() != "" || len(d.a.lost) != 0 {
		t.Errorf("the episode is not over: %+v, %d kept", d.a.jhold, len(d.a.lost))
	}
	if got := d.ev.with(1014); len(got) != 1 {
		t.Errorf("1014 lines = %q, want one", got)
	}
}

// Nothing due when the row goes bad: the start is still there a day later,
// though the step it was given in is long over.
func TestTheOneStartIsGivenAgainInEveryStep(t *testing.T) {
	d := newDayRig(t)
	d.tick() // the due backup, stored: nothing is due for a day
	journalSQL(t, d.a, strings.Replace(breakOneResult.breakSQL, "OLD.rowid = 2", "OLD.rowid = 3", 1))
	d.a.startBackup(context.Background(), scheduler.Output{Action: scheduler.ActionStart, Trigger: api.TriggerManual})
	d.a.runWG.Wait()
	// The lost run leaves its open row; the schedule counts from the good one.
	d.pass(20*time.Hour, func() {
		if len(d.starts) != 1 {
			t.Fatalf("a backup that is not due started at %v", *d.now)
		}
	})
	if d.a.backupsBlocked() != api.BlockedJournal {
		t.Error("the alarm ended without a stored result")
	}
	d.pass(7*time.Hour, nil)
	if len(d.starts) != 2 || d.a.backupsBlocked() != "" {
		t.Errorf("%d backups, the heartbeat says %q", len(d.starts), d.a.backupsBlocked())
	}
}

// The same on a running agent, without any repair.
func TestARunningAgentGetsPastOneBadRow(t *testing.T) {
	h := newHoldRig(t)
	h.breakIt(breakOneResult)
	h.forward(25 * time.Hour)
	h.waitTries("the backup whose result is lost", 1)
	h.want("held", 1)
	h.forward(61 * time.Second)
	waitFor(t, "the next backup at the console", holdWait, func() bool { return len(h.fc.closedRuns()) == 2 })
	waitFor(t, "a heartbeat without the reason", holdWait, func() bool { return h.lastBlocked() == "" })
	h.want("one more backup", 2)
	if got := h.ev.with(1014); len(got) != 1 {
		t.Errorf("1014 lines = %q, want one", got)
	}
}

// A result stored later is uploaded at once, not at the outbox's next look.
func TestAResultStoredLaterIsUploadedAtOnce(t *testing.T) {
	a, now, _ := holdAgent(t)
	rec := lostResult(*now, restic.OutcomeSuccess)
	if err := a.jr.StartRun(context.Background(), openOf(rec)); err != nil {
		t.Fatal(err)
	}
	a.lost = []api.RunRecord{rec}
	a.storeLostAtStop(context.Background())
	select {
	case <-a.kickOutbox:
	default:
		t.Error("the upload loop is not woken")
	}
}

// One busy moment of the journal is no alarm at a check-in; two failed tries
// are, also when the heartbeat's own read then works.
func TestCheckInTriesTheJournalTwice(t *testing.T) {
	for _, c := range []struct {
		fails int64
		want  api.BackupsBlocked
	}{{1, ""}, {2, api.BlockedJournal}} {
		fc := newFakeConsole(t)
		fakerestic.Use(t, "backup_ok")
		o := fakeOptions(t, enroll(t, fc))
		ev := &plbEventSink{}
		o.eventHook = ev.hook
		var n atomic.Int64
		o.journalReadFault = func() error {
			if n.Add(1) <= c.fails {
				return errors.New("database is locked")
			}
			return nil
		}
		if err := CheckIn(context.Background(), o); err != nil {
			t.Fatal(err)
		}
		if hb := fc.heartbeatList(); len(hb) != 1 || hb[0].BackupsBlocked != c.want {
			t.Errorf("%d failed tries: the heartbeat says %q, want %q", c.fails, hb[len(hb)-1].BackupsBlocked, c.want)
		}
		if got := ev.with(1014); len(got) != 0 {
			t.Errorf("check-in wrote %q", got)
		}
	}
}

// What the one start is not: a second one, one for the step after, one for a
// self-update, or one for a run that lost its own result meanwhile.
func TestTheOneStartOfALostResult(t *testing.T) {
	ctx := context.Background()
	given := func() (*Agent, *time.Time) {
		a, now, _ := holdAgent(t)
		a.baseCtx = ctx
		journalSQL(t, a, breakAllResults.breakSQL)
		rec := lostResult(*now, restic.OutcomeSuccess)
		if err := a.jr.StartRun(ctx, openOf(rec)); err != nil {
			t.Fatal(err)
		}
		if err := a.finishRow(ctx, rec); err == nil || !a.journalHeld(*now) {
			t.Fatal("no lost result, or no hold")
		}
		*now = now.Add(time.Minute)
		a.retryLostResults(ctx, *now)
		if a.journalHeld(*now) || a.journalHeld(now.Add(2*time.Minute-time.Second)) {
			t.Fatal("no start in the step after a failed try")
		}
		return a, now
	}
	a, now := given()
	if !a.journalHeld(now.Add(2 * time.Minute)) {
		t.Error("the start outlives its step")
	}
	a.jhold.alarmed = false
	if !a.journalStopsUpdate(*now) {
		t.Error("the start lets an update in")
	}
	a.startBackup(ctx, scheduler.Output{Action: scheduler.ActionStart, Trigger: api.TriggerManual})
	if !a.journalHeld(*now) {
		t.Error("a second start in the same step")
	}
	a.runWG.Wait()

	a, now = given()
	a.journalFailed(ctx, faultResult)
	if !a.journalHeld(*now) {
		t.Error("a run that ended in this step without its result leaves the step's start open")
	}
}
