package agent

import (
	"bytes"
	"context"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/internal/fakerestic"
	"github.com/c2tech-sys/cryobackup/internal/agent/supervisor"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// PL-T: the agent fix batch.

// ---- T1: an entry with a pid is kept while that pid's lock remains, running or not ----

// Windows reuses a killed restic's pid. The lock the killed run left names that pid; a restic
// this agent runs now has it too. The lock is still in the repository, so the entry stays.
func TestVerifyUnlockKeepsAPidEntryWhoseLockPidIsRunningNow(t *testing.T) {
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	fakerestic.Use(t, "hang_graceful")
	o := fakeOptions(t, dir)
	o.Logger = slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	o.cancelGrace = 3 * time.Second
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	cmd, err := restic.Backup(restic.BackupOptions{Host: testDeviceID, Roots: []string{`C:\fixture\tree`}})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := a.baseSpec(cmd)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = a.runRestic(ctx, plfRunID, spec)
	}()
	var pid int
	waitFor(t, "the running restic's pid", 20*time.Second, func() bool {
		for p := range a.sup.RunningPIDs() {
			pid = p
		}
		return pid != 0
	})
	defer func() { cancel(supervisor.ErrServiceStop); <-done }()

	host := plfHost(t)
	withPID, withoutPID := plfRunID+":"+strconv.Itoa(pid), plbBackupID
	t.Setenv(fakerestic.Locks, plfLockID+"="+host+"="+strconv.Itoa(pid))
	got := a.verifyUnlock(context.Background(), []string{withPID, withoutPID})
	// The entry with the pid is kept: its lock is there. The entry without one keeps the old
	// rule, because a lock whose pid is a restic running now may be that restic's own.
	if strings.Join(got, ",") != withPID {
		t.Errorf("kept = %v, want only %q", got, withPID)
	}
}
