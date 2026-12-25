package agent

import (
	"context"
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

// The clock is set back while the backup runs. Its record must still be one the console takes: a
// finish before the start is refused for good, and the good backup would never be reported.
func TestAClockSetBackDuringABackupKeepsItsRecordValid(t *testing.T) {
	d := newDayRig(t)
	inner, looks := d.a.clock, 0
	d.a.clock = func() time.Time { // back by an hour from the second look on, the start being the first
		if looks++; looks > 1 {
			return inner().Add(-time.Hour)
		}
		return inner()
	}
	in, ok := d.a.plannerInput(context.Background(), *d.now)
	if !ok {
		t.Fatal("no plan")
	}
	looks = 0
	d.a.startBackup(context.Background(), scheduler.Plan(in))
	d.a.runWG.Wait()
	rows, err := d.a.jr.RecentRuns(context.Background(), restic.KindBackup, 1)
	if err != nil || len(rows) != 1 || rows[0].Outcome != restic.OutcomeSuccess {
		t.Fatalf("rows %+v %v", rows, err)
	}
	if r := rows[0]; r.FinishedAt.Before(r.StartedAt) {
		t.Errorf("finished %v before its start %v", r.FinishedAt, r.StartedAt)
	}
	var rec api.RunRecord = rows[0].RunRecord
	if err := rec.Validate(); err != nil {
		t.Errorf("the console would refuse it: %v", err)
	}
	if looks < 2 {
		t.Fatalf("the clock was looked at %d times: the test proves nothing", looks)
	}
}
