package agent

import (
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/internal/fakerestic"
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
