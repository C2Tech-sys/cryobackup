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

// holdAgent is an agent that does not run, on a clock the test sets.
func holdAgent(t *testing.T) (a *Agent, now *time.Time, ev *plbEventSink) {
	t.Helper()
	fc := newFakeConsole(t)
	fakerestic.Use(t, "backup_ok")
	o := fakeOptions(t, enroll(t, fc))
	at := time.Now()
	o.Clock = func() time.Time { return at }
	ev = &plbEventSink{}
	o.eventHook = ev.hook
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return a, &at, ev
}

func TestJournalHoldLadder(t *testing.T) {
	ctx := context.Background()
	a, now, ev := holdAgent(t)
	for i, want := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		want *= time.Minute
		a.journalFailed(ctx, faultRow)
		a.journalFailed(ctx, faultRow) // a Back up now inside the wait does not lengthen it
		if !a.journalHeld(now.Add(want - time.Second)) {
			t.Fatalf("step %d: not held just before %v", i, want)
		}
		if a.journalHeld(now.Add(want)) {
			t.Fatalf("step %d: still held after %v", i, want)
		}
		if a.jhold.bad == 0 {
			t.Fatalf("step %d: the end of the wait ended the episode", i)
		}
		*now = now.Add(want)
	}
	if n := len(ev.with(1014)); n != 1 {
		t.Errorf("%d events, want 1", n)
	}
	a.journalWorked(faultRow)
	a.journalFailed(ctx, faultRow)
	if a.journalHeld(now.Add(time.Minute)) {
		t.Error("a new episode does not start at 1 minute")
	}
}

// Each fault ends only with what disproves it, and the episode with the last.
func TestJournalHoldFaultsEndSeparately(t *testing.T) {
	ctx := context.Background()
	a, now, ev := holdAgent(t)
	a.journalFailed(ctx, faultRead)
	a.journalFailed(ctx, faultRow)
	if got := ev.with(1014); len(got) != 1 || !strings.Contains(got[0], "cannot be read or written;") {
		t.Fatalf("events = %q", got)
	}
	a.journalWorked(faultRead)
	if !a.journalHeld(*now) || a.backupsBlocked() != api.BlockedJournal {
		t.Error("a good read ended the hold of a write")
	}
	a.journalWorked(faultRow)
	if a.journalHeld(*now) || a.jhold.bad != 0 || a.backupsBlocked() != "" {
		t.Error("the episode outlived its last fault")
	}

	// A start given up because of a read ends with a row that is written, not
	// with a good read.
	a.journalFailed(ctx, faultRead|faultStart)
	a.journalWorked(faultRead)
	if !a.journalHeld(now.Add(59*time.Second)) || a.journalHeld(now.Add(time.Minute)) {
		t.Error("a start given up does not hold for a minute")
	}
	if err := a.closedRow(ctx, lostResult(*now, restic.OutcomeSkipped)); err != nil || a.jhold.bad != 0 {
		t.Errorf("a written row did not end it: %v, %+v", err, a.jhold)
	}

	// A lost result holds without an end of its own: neither a good start nor
	// another run's row says anything about it.
	a.journalFailed(ctx, faultResult)
	*now = now.Add(time.Hour)
	if err := a.closedRow(ctx, lostResult(*now, restic.OutcomeSkipped)); err != nil {
		t.Fatal(err)
	}
	a.journalWorked(faultStart | faultRow)
	if !a.journalHeld(*now) {
		t.Error("an unrelated row ended the hold of a lost result")
	}
	a.journalWorked(faultHolds)
	if a.jhold.bad != 0 {
		t.Error("a stored result did not end the episode")
	}
}

// lostResult is a closed backup record.
func lostResult(now time.Time, o restic.Outcome) api.RunRecord {
	at := now.UTC()
	return api.RunRecord{ID: newULID(), Kind: restic.KindBackup, Trigger: api.TriggerSchedule, StartedAt: at, FinishedAt: &at,
		Outcome: o, Attempt: 1, AgentVersion: "0.5.0"}
}

func openOf(rec api.RunRecord) api.RunRecord {
	rec.Outcome, rec.FinishedAt = "", nil
	return rec
}

// Storing a kept result again: a run gets one result and one 1013, whatever
// became of its row.
func TestStoringALostResultAgain(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		seed func(*testing.T, *Agent, api.RunRecord)
	}{
		{"the row is open", func(t *testing.T, a *Agent, rec api.RunRecord) {
			if err := a.jr.StartRun(ctx, openOf(rec)); err != nil {
				t.Fatal(err)
			}
		}},
		{"the first write was stored although it failed", func(t *testing.T, a *Agent, rec api.RunRecord) {
			if err := a.jr.InsertFinished(ctx, rec); err != nil {
				t.Fatal(err)
			}
		}},
		{"the row is gone", func(*testing.T, *Agent, api.RunRecord) {}},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, now, ev := holdAgent(t)
			rec := lostResult(*now, restic.OutcomeInterrupted)
			c.seed(t, a, rec)
			a.lost = []api.RunRecord{rec}
			for range 2 {
				a.storeLostAtStop(ctx)
			}
			if len(a.lost) != 0 {
				t.Fatal("still kept")
			}
			rows, err := a.jr.RecentRuns(ctx, restic.KindBackup, 5)
			if err != nil || len(rows) != 1 || rows[0].ID != rec.ID || rows[0].Outcome != rec.Outcome {
				t.Errorf("rows = %+v, %v", rows, err)
			}
			if got := ev.with(1013); len(got) != 1 {
				t.Errorf("1013 lines = %q, want one", got)
			}
		})
	}
}

// The newer result ends the episode even when the older one still fails; the
// older is then left to the next start.
func TestANewerResultEndsTheEpisodeOfAnOlderThatStillFails(t *testing.T) {
	ctx := context.Background()
	a, now, _ := holdAgent(t)
	older, newer := lostResult(*now, restic.OutcomeSuccess), lostResult(now.Add(time.Second), restic.OutcomeSuccess)
	for _, rec := range []api.RunRecord{older, newer} {
		if err := a.jr.StartRun(ctx, openOf(rec)); err != nil {
			t.Fatal(err)
		}
	}
	journalSQL(t, a, "CREATE TRIGGER one BEFORE UPDATE OF finished_at ON runs WHEN OLD.id = '"+older.ID+"' BEGIN SELECT RAISE(ABORT, 'bad page'); END")
	if err := a.finishRow(ctx, older); err == nil || !a.journalHeld(now.Add(time.Hour)) {
		t.Fatal("the older result is not lost, or does not hold")
	}
	if err := a.finishRow(ctx, newer); err != nil {
		t.Fatal(err)
	}
	if a.jhold.bad != 0 || len(a.lost) != 0 {
		t.Errorf("hold = %+v, %d results kept", a.jhold, len(a.lost))
	}
}

func TestJournalFailuresAfterTheStopCountAsNothing(t *testing.T) {
	a, _, ev := holdAgent(t)
	a.stopping = true
	for range 3 {
		a.journalFailed(context.Background(), faultRow)
	}
	if a.jhold.bad != 0 || len(ev.with(1014)) != 0 {
		t.Error("a failure during the stop was counted")
	}
}

// The heartbeat's reason: the first of state_dir, repo_key, restic, journal.
func TestHeartbeatBackupsBlockedOrder(t *testing.T) {
	a, _, _ := holdAgent(t)
	want := func(b api.BackupsBlocked) {
		t.Helper()
		hb := a.buildHeartbeat(context.Background())
		if hb.BackupsBlocked != b {
			t.Errorf("backups_blocked = %q, want %q", hb.BackupsBlocked, b)
		}
		if err := hb.Validate(); err != nil {
			t.Error(err)
		}
	}
	want("")
	a.jhold = journalHold{bad: faultRow, alarmed: true}
	want(api.BlockedJournal)
	a.resticErr = errors.New("hash")
	want(api.BlockedRestic)
	a.repoMissing = true
	want(api.BlockedRepoKey)
	a.stateErr = errors.New("dacl")
	want(api.BlockedStateDir)
}

// The whole updater against a journal that takes no row: the release is
// downloaded, then waits as before_backup, and is installed only after a
// backup got through.
func TestTheSelfUpdateWaitsOutAFailingJournal(t *testing.T) {
	fc := newFakeConsole(t)
	fakerestic.Use(t, "backup_ok")
	o, tasks := updatableOptions(t, fc)
	var offset atomic.Int64
	o.Clock = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	seed, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	seed.Close()
	journalSQL(t, seed, breakInserts.breakSQL)
	r := start(t, o)
	waiting := func() int {
		n := 0
		for _, hb := range fc.heartbeatList() {
			if u := hb.Update; u != nil && u.State == api.UpdateWaiting && u.Reason == api.UpdateReasonBeforeBackup {
				n++
			}
		}
		return n
	}
	waitFor(t, "heartbeats that say waiting, before_backup", holdWait, func() bool { return waiting() >= 5 })
	if n := tasks.count(); n != 0 || len(fc.closedRuns()) != 0 {
		t.Fatalf("%d tasks, %d runs: the update was handed over while the journal fails", n, len(fc.closedRuns()))
	}
	journalSQL(t, r.a, breakInserts.healSQL)
	offset.Add(int64(61 * time.Second))
	waitFor(t, "the hand-off", holdWait, func() bool { return tasks.count() == 2 })
	waitFor(t, "the backup that came first", holdWait, func() bool { return len(fc.closedRuns()) == 1 })
}

// One result that cannot be stored does not keep back those behind it, and a
// journal that takes no run at all loses none of them.
func TestSeveralLostResults(t *testing.T) {
	ctx := context.Background()
	a, now, _ := holdAgent(t)
	var recs []api.RunRecord
	for i := range 3 {
		rec := lostResult(now.Add(time.Duration(i)*time.Second), restic.OutcomeSuccess)
		if err := a.jr.StartRun(ctx, openOf(rec)); err != nil {
			t.Fatal(err)
		}
		recs = append(recs, rec)
	}
	kept := func() string {
		var ids []string
		for _, rec := range a.lost {
			ids = append(ids, rec.ID)
		}
		return strings.Join(ids, " ")
	}
	a.lost = append([]api.RunRecord(nil), recs...)

	journalSQL(t, a, "CREATE TRIGGER every BEFORE UPDATE OF finished_at ON runs BEGIN SELECT RAISE(ABORT, 'disk full'); END")
	if a.storeLost(ctx) {
		t.Error("a journal that takes no result is said to take runs")
	}
	if want := recs[0].ID + " " + recs[1].ID + " " + recs[2].ID; kept() != want {
		t.Fatalf("kept %q, want all three", kept())
	}

	journalSQL(t, a, "DROP TRIGGER every")
	journalSQL(t, a, "CREATE TRIGGER one BEFORE UPDATE OF finished_at ON runs WHEN OLD.id = '"+recs[0].ID+"' BEGIN SELECT RAISE(ABORT, 'bad page'); END")
	if !a.storeLost(ctx) {
		t.Error("one bad row is said to be a journal that takes no run")
	}
	if kept() != recs[0].ID {
		t.Errorf("kept %q, want only the first", kept())
	}
}
