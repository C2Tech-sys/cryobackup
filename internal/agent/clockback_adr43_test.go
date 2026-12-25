package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/internal/fakerestic"
	"github.com/c2tech-sys/cryobackup/internal/agent/scheduler"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// ADR 0043: a backup made while the clock was 25 hours ahead, then the clock is set right. One
// backup follows, and after it the ordinary day: before, one followed the other until the clock
// passed the first.
func TestAClockSetBackIsOneBackupThenOneADay(t *testing.T) {
	d := newDayRig(t) // its clock is 25 hours past the first backup, whose times are the true ones
	d.tick()          // the backup of the wrong clock
	if len(d.starts) != 1 {
		t.Fatalf("%d backups on the wrong clock, want 1", len(d.starts))
	}
	d.starts = nil
	*d.now = d.now.Add(-24 * time.Hour)
	d.tick()
	if len(d.starts) != 1 {
		t.Fatalf("%d backups at the correction, want 1", len(d.starts))
	}
	d.pass(23*time.Hour, nil)
	if len(d.starts) != 1 {
		t.Fatalf("%d backups in the day of the correction, want 1: %v", len(d.starts), d.starts)
	}
	d.pass(2*24*time.Hour, nil)
	if n := len(d.starts); n < 2 || n > 3 {
		t.Fatalf("%d backups in three days, want one a day: %v", n, d.starts)
	}
}

// The backup on the wrong clock failed: its retry does not wait for the clock to come back to it.
func TestAFailedBackupAheadDoesNotStopTheBackups(t *testing.T) {
	d := newDayRig(t)
	*d.now = d.now.Add(9 * 24 * time.Hour) // about ten days ahead
	fakerestic.Use(t, "exit10")
	d.tick()
	if len(d.starts) != 1 || len(d.ev.with(1011)) != 1 {
		t.Fatalf("%d backups ahead, failures %q; want one that failed", len(d.starts), d.ev.with(1011))
	}
	fakerestic.Use(t, "backup_ok")
	*d.now = d.now.Add(-9 * 24 * time.Hour)
	d.starts = nil
	d.pass(2*time.Minute, nil)
	if len(d.starts) != 1 {
		t.Fatalf("%d backups after the correction, want 1", len(d.starts))
	}
}

// The clock is set back between a run's start and its end. Its record must still be one the console
// takes: a finish before the start is refused for good, and a good backup would never be reported.
func TestAClockSetBackDuringARunKeepsItsRecordValid(t *testing.T) {
	ctx := context.Background()
	stop, cancel := context.WithCancelCause(ctx)
	cancel(errors.New("cancelled"))
	early := func(d *dayRig) *api.RunRecord { // a run that started before the clock was set back
		return &api.RunRecord{ID: "01JA0000000000000000000009", Kind: restic.KindBackup, Trigger: api.TriggerSchedule,
			StartedAt: d.now.Add(time.Hour).UTC(), Attempt: 1, AgentVersion: "test"}
	}
	for _, tc := range []struct {
		name string
		run  func(d *dayRig)
		want restic.Outcome
	}{
		{"finished", func(d *dayRig) { d.backupWithStep(t) }, restic.OutcomeSuccess},
		{"refused before the start", func(d *dayRig) { d.a.cfg.CustomerID = ""; d.backupWithStep(t) }, restic.OutcomeFailed},
		{"deferred by the fleet cap", func(d *dayRig) { d.a.deferForCap(ctx, early(d), 60) }, restic.OutcomeDeferred},
		{"stopped while it waited", func(d *dayRig) { d.a.journalStoppedBeforeStart(stop, ctx, early(d)) }, restic.OutcomeCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDayRig(t)
			want := d.now.UTC().Truncate(time.Millisecond)
			if tc.want == restic.OutcomeDeferred || tc.want == restic.OutcomeCancelled {
				want = want.Add(time.Hour)
			}
			tc.run(d)
			rows, err := d.a.jr.RecentRuns(ctx, restic.KindBackup, 1)
			if err != nil || len(rows) != 1 || rows[0].Outcome != tc.want {
				t.Fatalf("rows %+v %v", rows, err)
			}
			if !rows[0].StartedAt.Equal(want) {
				t.Fatalf("started %v, want %v: the clock was not set back after the start", rows[0].StartedAt, want)
			}
			rec := rows[0].RunRecord
			if err := rec.Validate(); err != nil {
				t.Errorf("the console would refuse it (%v to %v): %v", rec.StartedAt, rec.FinishedAt, err)
			}
		})
	}
}

// backupWithStep makes the due backup with a clock that goes back an hour right after the run's
// record took its start: the third look, after the plan's own and the running mark's.
func (d *dayRig) backupWithStep(t *testing.T) {
	t.Helper()
	in, ok := d.a.plannerInput(context.Background(), *d.now)
	if !ok {
		t.Fatal("no plan")
	}
	inner := d.a.clock
	var looks atomic.Int32
	d.a.clock = func() time.Time {
		if looks.Add(1) > 2 {
			return inner().Add(-time.Hour)
		}
		return inner()
	}
	defer func() { d.a.clock = inner }()
	d.a.startBackup(context.Background(), scheduler.Plan(in))
	d.a.runWG.Wait()
}

// The waits an agent keeps in memory follow the wall clock. It started, and was turned away by the
// fleet cap, 25 hours ahead; after the correction neither may hold the backups until then.
func TestStartupDelayAndLeaseWaitEndWhenTheClockIsSetBack(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait func(d *dayRig)
	}{
		{"startup delay", func(d *dayRig) {
			d.a.pol.Policy.Schedule.StartupDelayS = 120
			d.a.boot = d.now.Add(25 * time.Hour)
		}},
		{"fleet cap", func(d *dayRig) {
			d.a.leaseSince = d.now.Add(25 * time.Hour)
			d.a.leaseNotBefore, d.a.leaseCapped = d.a.leaseSince.Add(time.Minute), true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDayRig(t)
			tc.wait(d)
			if st, _ := d.a.serviceState(scheduler.Facts{}); st == api.ServiceDeferred {
				t.Error("the heartbeat says deferred")
			}
			d.pass(3*time.Minute, nil)
			if len(d.starts) != 1 {
				t.Fatalf("%d backups after the correction, want 1", len(d.starts))
			}
		})
	}
}

// A refusal of a start holds the next one, and no longer once the clock is set back.
func TestALeaseWaitKnowsWhenItBegan(t *testing.T) {
	for _, capped := range []bool{true, false} { // the fleet cap; a request the console refused (4xx)
		d := newDayRig(t)
		d.a.clock = time.Now // the real one, whose times carry a monotonic reading
		d.a.mu.Lock()
		d.a.refuseLeaseLocked(time.Minute, capped)
		since := d.a.leaseSince
		if d.a.leaseCapped != capped {
			t.Errorf("capped = %v, want %v", d.a.leaseCapped, capped)
		}
		d.a.mu.Unlock()
		if since != since.Round(0) {
			t.Error("the wait began at a time with a monotonic reading: a clock set back would not show")
		}
		in, _ := d.a.plannerInput(context.Background(), since)
		if !in.LeaseNotBefore.Equal(since.Add(time.Minute)) {
			t.Errorf("held until %v, want a minute after %v", in.LeaseNotBefore, since)
		}
		if in, _ = d.a.plannerInput(context.Background(), since.Add(-25*time.Hour)); !in.LeaseNotBefore.IsZero() {
			t.Errorf("still held until %v after the clock was set back", in.LeaseNotBefore)
		}
	}
}
