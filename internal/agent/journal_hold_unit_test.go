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
		if !a.journalBad() {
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
	if a.journalHeld(*now) || a.journalBad() || a.backupsBlocked() != "" {
		t.Error("the episode outlived its last fault")
	}

	// A device that loses every result: a good start in between says nothing.
	a.journalFailed(ctx, faultResult)
	*now = now.Add(time.Minute)
	a.journalWorked(faultRow)
	a.journalFailed(ctx, faultResult)
	if !a.journalHeld(now.Add(119*time.Second)) || a.journalHeld(now.Add(2*time.Minute)) {
		t.Error("the second lost result does not hold for 2 minutes")
	}
	if n := len(ev.with(1014)); n != 2 {
		t.Errorf("%d events over two episodes, want 2", n)
	}
	a.journalWorked(faultWrites)
	if a.journalBad() {
		t.Error("a stored result did not end the episode")
	}
}

func TestJournalFailuresAfterTheStopCountAsNothing(t *testing.T) {
	a, _, ev := holdAgent(t)
	a.stopping = true
	for range 3 {
		a.journalFailed(context.Background(), faultRow)
	}
	if a.journalBad() || len(ev.with(1014)) != 0 {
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
	waitFor(t, "heartbeats that say waiting, before_backup", 30*time.Second, func() bool { return waiting() >= 5 })
	if n := tasks.count(); n != 0 || len(fc.closedRuns()) != 0 {
		t.Fatalf("%d tasks, %d runs: the update was handed over while the journal fails", n, len(fc.closedRuns()))
	}
	journalSQL(t, r.a, breakInserts.healSQL)
	offset.Add(int64(61 * time.Second))
	waitFor(t, "the hand-off", 30*time.Second, func() bool { return tasks.count() == 2 })
	waitFor(t, "the backup that came first", 10*time.Second, func() bool { return len(fc.closedRuns()) == 1 })
}
