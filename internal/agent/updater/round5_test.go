package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

// Fix round of the blind verification (attempt 2).

// errSharingViolation stands in for a staged MSI that Windows Installer
// still holds open.
var errSharingViolation = errors.New("injected: the process cannot access the file because it is being used by another process")

// lockStaged makes every copy out of staging fail until the returned
// function is called.
func lockStaged(t *testing.T, f *fixture) (unlock func()) {
	t.Helper()
	old := openCopySource
	t.Cleanup(func() { openCopySource = old })
	openCopySource = func(path string) (*os.File, error) {
		if filepath.Dir(path) == f.paths.StagingDir() {
			return nil, errSharingViolation
		}
		return old(path)
	}
	return func() { openCopySource = old }
}

// confirmable is a hand-off whose MSI installed, with the new version
// started and waiting for its first accepted check-in.
func confirmable(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.toInstalling()
	f.host.Release()
	f.setPhase(PhaseInstalled, func(h *Handoff) { h.InstallExitCode = ptr(0) })
	f.restart(testTarget)
	f.u.Startup(context.Background())
	return f
}

// HIGH 1: the new service starts before msiexec exits, so its first check-in
// can confirm while the staged MSI is still held open. The confirmation
// stands (updated, the guard disarmed), but the record is kept confirmed
// until a checked copy of the MSI is update\current's rollback copy; the
// copy is tried again at every check-in.
func TestConfirmWithTheStagedMSIHeldOpenKeepsTheRecordUntilTheCopyIsInPlace(t *testing.T) {
	f := confirmable(t)
	unlock := lockStaged(t, f)
	before := dirNames(t, f.paths.CurrentDir())

	f.u.CheckedIn(f.u.Status())
	f.wantState(api.UpdateUpdated, "")
	if h := f.record(); h.Phase != PhaseConfirmed {
		t.Fatalf("phase %s, want confirmed kept", h.Phase)
	}
	if n := f.tasks.live(); len(n) != 0 {
		t.Fatalf("the guard is armed after the confirmation: %v", n)
	}
	if n := dirNames(t, f.paths.CurrentDir()); !slices.Equal(n, before) {
		t.Fatalf("update\\current %v -> %v before the new copy was in place", before, n)
	}
	if n := dirNames(t, f.paths.StagingDir()); !slices.Equal(n, []string{testMSIName}) {
		t.Fatalf("staging %v: the staged MSI must stay for the next try", n)
	}
	if f.ev.count(EventNoRollback) != 1 || f.ev.count(EventUpdated) != 1 {
		t.Fatalf("events %v", f.ev.ids())
	}
	// Still held: nothing changes, nothing is reported twice.
	f.u.CheckedIn(f.u.Status())
	f.restart(testTarget)
	f.u.Startup(context.Background())
	f.u.CheckedIn(f.u.Status())
	if f.record().Phase != PhaseConfirmed || f.ev.count(EventUpdated) != 1 {
		t.Fatalf("phase %s, events %v", f.record().Phase, f.ev.ids())
	}

	// msiexec exits: the next check-in puts the copy in place, then clears.
	unlock()
	f.u.CheckedIn(f.u.Status())
	if fileExists(f.paths.Handoff()) {
		t.Fatal("the record stays after the copy succeeded")
	}
	if n := dirNames(t, f.paths.CurrentDir()); !slices.Equal(n, []string{testMSIName}) {
		t.Fatalf("I5: update\\current = %v", n)
	}
	sum, n, err := fileSHA256(filepath.Join(f.paths.CurrentDir(), testMSIName))
	if err != nil || sum != sha(f.msi) || n != int64(len(f.msi)) {
		t.Fatalf("the rollback copy is not the release's MSI: %v", err)
	}
	if f.ev.count(EventUpdated) != 1 {
		t.Fatalf("events %v", f.ev.ids())
	}
	f.u.mu.Lock()
	idle := f.u.confirming == nil
	f.u.mu.Unlock()
	if !idle {
		t.Fatal("still confirming after the clean-up")
	}
}

// MED 2: the old rollback copy is never removed before its replacement is in
// place, even when it has the artifact's file name: a failed copy leaves it
// as it was; a copy that does not match the manifest is not used.
func TestTheOldRollbackCopyStaysUntilItsReplacementIsInPlace(t *testing.T) {
	f := newFixture(t)
	// The rollback copy of 0.4.2 under the name the 0.5.0 artifact has.
	old := filepath.Join(f.paths.CurrentDir(), "cryobackup-agent-"+testRunning+".msi")
	same := filepath.Join(f.paths.CurrentDir(), testMSIName)
	if err := os.Rename(old, same); err != nil {
		t.Fatal(err)
	}
	oldSum, _, _ := fileSHA256(same)
	f.toInstalling()
	f.host.Release()
	f.setPhase(PhaseInstalled, func(h *Handoff) { h.InstallExitCode = ptr(0) })
	f.restart(testTarget)
	f.u.Startup(context.Background())

	unlock := lockStaged(t, f)
	f.u.CheckedIn(f.u.Status())
	if sum, _, err := fileSHA256(same); err != nil || sum != oldSum {
		t.Fatalf("the old rollback copy changed before its replacement was in place: %v", err)
	}
	unlock()

	// The staged file no longer matches the manifest: not used, kept.
	staged := f.paths.Staged(testMSIName)
	if err := os.WriteFile(staged, []byte("MSI:0.5.0\nnot the release"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.u.CheckedIn(f.u.Status())
	if sum, _, _ := fileSHA256(same); sum != oldSum || f.record().Phase != PhaseConfirmed {
		t.Fatal("a copy that does not match the manifest replaced the rollback copy or ended the hand-off")
	}
	if n := dirNames(t, f.paths.CurrentDir()); !slices.Equal(n, []string{testMSIName}) {
		t.Fatalf("a temporary copy was left: %v", n)
	}

	// The right file again: replaced in one rename, then cleared.
	if err := os.WriteFile(staged, f.msi, 0o600); err != nil {
		t.Fatal(err)
	}
	f.u.CheckedIn(f.u.Status())
	if sum, _, _ := fileSHA256(same); sum != sha(f.msi) || fileExists(f.paths.Handoff()) {
		t.Fatal("the new rollback copy is not in place or the record stays")
	}
}

// LOW 5: a rolled_back record is confirmed only by the target version and,
// when its msiexec asked for a restart, only after the machine restarted
// (a boot time that is not known proves no restart).
func TestARolledBackRecordIsConfirmedOnlyByTheTargetAfterItsRestart(t *testing.T) {
	setup := func(t *testing.T, reinstall int) *fixture {
		f := newFixture(t)
		f.toInstalling()
		f.host.Release()
		f.setPhase(PhaseRolledBack, func(h *Handoff) {
			h.Reason, h.UninstallExitCode, h.ReinstallExitCode = api.UpdateReasonNotConfirmed, ptr(0), ptr(reinstall)
		})
		f.tasks.defs = nil
		return f
	}
	// The record's target running, its restart still pending: kept.
	f := setup(t, exitSuccessRebootRequired)
	f.restart(testTarget)
	f.u.Startup(context.Background())
	f.u.mu.Lock()
	pending := f.record()
	f.u.confirming = &pending // as if waiting from before
	f.u.mu.Unlock()
	f.u.CheckedIn(f.u.Status())
	if f.record().Phase != PhaseRolledBack {
		t.Fatalf("confirmed before the restart: %s", f.record().Phase)
	}
	// The boot time unknown: still kept.
	f.boot = time.Time{}
	f.clock.Add(time.Hour)
	f.restart(testTarget)
	f.u.Startup(context.Background())
	f.u.CheckedIn(f.u.Status())
	if f.record().Phase != PhaseRolledBack {
		t.Fatal("confirmed with the boot time unknown")
	}
	// Restarted after the rollback, and the target runs: confirmed.
	f.boot = f.clock.Now().Add(-time.Minute)
	f.restart(testTarget)
	f.u.Startup(context.Background())
	f.u.CheckedIn(f.u.Status())
	f.wantState(api.UpdateUpdated, "")

	// A version that is not the target never confirms the record, even
	// handed one (a stale pointer).
	f = setup(t, 0)
	rec := f.record()
	f.restart("0.3.0")
	f.u.mu.Lock()
	f.u.confirming = &rec
	f.u.mu.Unlock()
	f.u.CheckedIn(f.u.Status())
	if h, ok, _ := f.paths.readHandoff(); ok && h.Phase == PhaseConfirmed {
		t.Fatal("a version other than the target confirmed")
	}
}

// LOW 5: the guard and the new agent, interleaved deterministically, lock
// order both ways.
func TestGuardAndNewAgentRaceForTheRecord(t *testing.T) {
	t.Run("guard first: the agent waits, then does not confirm a pending rollback", func(t *testing.T) {
		f := newFixture(t)
		f.toInstalling()
		f.host.Release()
		f.setPhase(PhaseInstalled, func(h *Handoff) { h.InstallExitCode = ptr(0) })
		rec := f.record()
		f.restart(testTarget)
		f.u.Startup(context.Background())
		inUninstall, finish := make(chan struct{}), make(chan struct{})
		r := &fakeRunner{answer: func(_ string, args []string) (int, error) {
			if args[0] == "/x" {
				close(inUninstall)
				<-finish
				return 0, nil
			}
			return exitSuccessRebootRequired, nil // the reinstall asks for a restart
		}}
		o := InstallOptions{Paths: f.paths, Runner: r, Tasks: f.tasks, Service: &fakeService{}, Clock: f.clock.Now,
			Sleep: sleepClock(f), LockWait: time.Second, BusyWait: time.Millisecond}
		f.clock.now = rec.Deadline.Add(time.Minute)
		done := make(chan GuardOutcome)
		go func() { out, _ := RunGuard(context.Background(), o, rec.ID); done <- out }()
		<-inUninstall // the guard holds the lock, rolling back
		f.u.CheckedIn(f.u.Status())
		if s := f.status(); s != nil && s.State == api.UpdateUpdated {
			t.Fatal("confirmed while the guard held the lock")
		}
		if h := f.record(); h.Phase != PhaseRollingBack {
			t.Fatalf("phase %s while the guard works", h.Phase)
		}
		close(finish)
		if out := <-done; out != GuardRolledBack {
			t.Fatalf("guard %s", out)
		}
		// The rollback waits for its restart: the agent that still runs
		// (until that restart) does not confirm.
		f.u.CheckedIn(f.u.Status())
		if h := f.record(); h.Phase != PhaseRolledBack {
			t.Fatalf("phase %s after the guard's rollback", h.Phase)
		}
		if s := f.status(); s != nil && s.State == api.UpdateUpdated {
			t.Fatal("confirmed a rollback that waits for its restart")
		}
	})
	t.Run("agent first: the guard waits, then finds it confirmed and does nothing", func(t *testing.T) {
		f := confirmable(t)
		rec := f.record()
		inCopy, finish := make(chan struct{}), make(chan struct{})
		old := openCopySource
		t.Cleanup(func() { openCopySource = old })
		openCopySource = func(path string) (*os.File, error) {
			if filepath.Dir(path) == f.paths.StagingDir() {
				close(inCopy)
				<-finish
			}
			return old(path)
		}
		agentDone := make(chan struct{})
		go func() { f.u.CheckedIn(f.u.Status()); close(agentDone) }()
		<-inCopy // the agent holds the lock, putting the rollback copy in place
		r := &fakeRunner{}
		o := InstallOptions{Paths: f.paths, Runner: r, Tasks: f.tasks, Service: &fakeService{}, Clock: f.clock.Now,
			Sleep: sleepClock(f), LockWait: 100 * time.Millisecond, BusyWait: time.Millisecond}
		f.clock.Add(time.Hour) // past the deadline
		if out, _ := RunGuard(context.Background(), o, rec.ID); out != GuardConfirmed {
			t.Fatalf("guard during the clean-up: %s", out)
		}
		close(finish)
		<-agentDone
		if out, _ := RunGuard(context.Background(), o, rec.ID); out != GuardNothing {
			t.Fatalf("guard after the clean-up: %s", out)
		}
		if c := r.msiexecCalls(); len(c) != 0 {
			t.Fatalf("the guard ran msiexec after the confirmation: %v", c)
		}
		f.wantState(api.UpdateUpdated, "")
		if fileExists(f.paths.Handoff()) {
			t.Fatal("the record stays")
		}
		if n := dirNames(t, f.paths.CurrentDir()); !slices.Equal(n, []string{testMSIName}) {
			t.Fatalf("I5: update\\current = %v", n)
		}
	})
}
