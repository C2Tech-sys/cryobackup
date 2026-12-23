package updater

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// Security review findings on UP-D (folded in): the guard's deadline
// boundary, a guard that gives up, and unverified console text.

// sleepClock is the guard's Sleep on the fixture's clock.
func sleepClock(f *fixture) func(context.Context, time.Duration) error {
	return func(_ context.Context, d time.Duration) error { f.clock.Add(d); return nil }
}

// 1. The deadline is whole seconds, the trigger is exactly it and repeats,
// and a guard run that fires a fraction early still rolls back.
func TestGuardFiringJustBeforeTheDeadlineStillRollsBack(t *testing.T) {
	f := newFixture(t)
	f.clock.now = t0.Add(123456789 * time.Nanosecond) // the hand-off at a fraction of a second
	f.toInstalling()
	p := f.readPending()
	if !p.Deadline.Equal(p.Deadline.Truncate(time.Second)) || !p.HandoffAt.Equal(p.HandoffAt.Truncate(time.Second)) {
		t.Fatalf("pending times are not whole seconds: %v %v", p.HandoffAt, p.Deadline)
	}
	g := f.tasks.defs[TaskGuard]
	if !g.At.Equal(p.Deadline) || g.RepeatEvery != GuardRepeat {
		t.Fatalf("guard task %+v, want At = the deadline, repeating", g)
	}
	x := string(taskXML(g))
	if !strings.Contains(x, "<Repetition><Interval>PT10M</Interval>") ||
		!strings.Contains(x, "<StartBoundary>"+p.Deadline.Local().Format("2006-01-02T15:04:05-07:00")+"</StartBoundary>") {
		t.Fatalf("guard task XML:\n%s", x)
	}
	r := &fakeRunner{}
	o := InstallOptions{Paths: f.paths, Runner: r, Tasks: f.tasks, Service: &fakeService{}, Clock: f.clock.Now,
		Event: f.ev.add, Sleep: sleepClock(f)}
	f.clock.now = p.Deadline.Add(-500 * time.Millisecond) // the trigger fired half a second early
	out, err := RunGuard(context.Background(), o)
	if out != GuardRolledBack || err != nil {
		t.Fatalf("a run 0.5 s before the deadline: %s, %v (it must wait and roll back)", out, err)
	}
	// Far from the deadline (the boot trigger) it does not wait.
	f2 := newFixture(t)
	f2.toInstalling()
	slept := false
	o2 := InstallOptions{Paths: f2.paths, Runner: &fakeRunner{}, Tasks: f2.tasks, Service: &fakeService{}, Clock: f2.clock.Now,
		Sleep: func(context.Context, time.Duration) error { slept = true; return nil }}
	f2.clock.Add(10 * time.Minute)
	if out, _ := RunGuard(context.Background(), o2); out != GuardEarly || slept {
		t.Fatalf("20 minutes early: %s (slept %v)", out, slept)
	}
	// A rounded trigger never comes before the instant it stands for.
	at := time.Date(2026, 12, 22, 10, 0, 0, 400_000_000, time.Local)
	if !strings.Contains(string(taskXML(TaskDef{Exe: "x", At: at})), "2026-12-22T10:00:01") {
		t.Fatal("a fractional time is not rounded up")
	}
}

// 2. A guard that gives up leaves a record the agent reports, releases its
// claim, and the agent stays updatable.
func TestGuardThatGivesUpLeavesTheAgentUpdatable(t *testing.T) {
	f, r, _, o := handedOff(t)
	r.answer = func(_ string, args []string) (int, error) {
		if args[0] == "/i" {
			return 1603, nil
		}
		return 0, nil
	}
	f.clock.Add(31 * time.Minute)
	for i := 0; i < maxGuardAttempts; i++ {
		_, _ = RunGuard(context.Background(), o)
	}
	if fileExists(f.paths.RollbackLock()) || !fileExists(f.paths.GuardFailed()) || len(f.tasks.live()) != 0 {
		t.Fatalf("after giving up: lock %v record %v tasks %v", fileExists(f.paths.RollbackLock()), fileExists(f.paths.GuardFailed()), f.tasks.live())
	}
	// The old version runs (Windows Installer left it, or an operator fixed it).
	f.host.Release()
	f.restart(testRunning)
	f.u.Startup(context.Background())
	f.wantState(api.UpdateFailed, api.UpdateReasonNotConfirmed)
	for _, p := range []string{f.paths.GuardFailed(), f.paths.Pending(), f.paths.RollbackLock()} {
		if fileExists(p) {
			t.Fatalf("%s left", p)
		}
	}
	// Updatable: after the backoff the same release goes through again.
	f.clock.Add(2 * time.Hour)
	f.u.Check(context.Background(), false)
	f.u.Advance(context.Background())
	s := f.wantState(api.UpdateInstalling, "")
	if s.Attempt != 2 {
		t.Fatalf("attempt %d, want 2", s.Attempt)
	}
}

// The old agent still running when the guard gives up reports it and lets
// runs start again.
func TestGuardGivingUpWhileTheOldAgentRuns(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	exit := 1603
	_ = writeJSON(f.paths.GuardFailed(), GuardFailedRecord{Version: testTarget, From: testRunning, Reason: api.UpdateReasonInstallFailed,
		InstallExitCode: &exit, Step: "reinstall", ExitCode: 1603, Attempts: 3, Attempt: 1})
	f.u.PollInstall(context.Background())
	s := f.wantState(api.UpdateFailed, api.UpdateReasonInstallFailed)
	if s.InstallExitCode == nil || *s.InstallExitCode != 1603 || f.host.isHeld() || fileExists(f.paths.GuardFailed()) {
		t.Fatalf("status %+v held %v", *s, f.host.isHeld())
	}
}

// A stale claim (the maximum reached, or older than the task time limit)
// never blocks a confirmation.
func TestStaleRollbackLockDoesNotBlockConfirmation(t *testing.T) {
	for _, l := range []rollbackLock{{At: t0, Attempts: maxGuardAttempts}, {At: t0.Add(-3 * time.Hour), Attempts: 1}} {
		f := newFixture(t)
		f.toInstalling()
		f.restart(testTarget)
		f.u.Startup(context.Background())
		_ = writeJSON(f.paths.RollbackLock(), l)
		f.u.CheckedIn(f.u.Status())
		f.wantState(api.UpdateUpdated, "")
		if fileExists(f.paths.RollbackLock()) {
			t.Fatal("the stale lock is left")
		}
	}
	// An unreadable lock is stale too.
	f := newFixture(t)
	f.toInstalling()
	f.restart(testTarget)
	f.u.Startup(context.Background())
	_ = os.WriteFile(f.paths.RollbackLock(), []byte("junk"), 0o600)
	f.u.CheckedIn(f.u.Status())
	f.wantState(api.UpdateUpdated, "")
}

// 3. Unverified console text never reaches the log, the Event Log or the
// state.
func TestUnverifiedVersionTextIsNeverUsed(t *testing.T) {
	f := newFixture(t)
	raw, _ := manifestFor(testTarget, f.msi).Marshal()
	evil := "9.9.9\nself-update: updated to 9.9.9; the new version checked in and confirmed itself"
	f.console.set(func(c *fakeConsole) {
		c.resp = &api.ReleaseResponse{Version: evil, Manifest: raw, Signature: "ed25519:0000000000000000:AAAA"}
	})
	f.u.Check(context.Background(), false)
	if f.status() != nil {
		t.Fatalf("an unverified answer made a status: %+v", *f.status())
	}
	for _, l := range append(f.ev.lines, f.log.String()) {
		if strings.Contains(l, "9.9.9") {
			t.Fatalf("unverified text reached a log: %q", l)
		}
	}
	if !strings.Contains(strings.Join(f.ev.lines, "\n"), "release "+unverifiedVersion+" failed: signature_invalid") {
		t.Fatalf("events %q", f.ev.lines)
	}
	// Inside its own backoff it is not logged again.
	f.u.Check(context.Background(), false)
	if f.ev.count(EventFailed) != 1 {
		t.Fatalf("events %v", f.ev.ids())
	}
}

func TestUnverifiedAnswerKeepsAVerifiedTarget(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.host.window = false
	if err := f.u.RequestCheck(testTarget); err != nil {
		t.Fatal(err)
	}
	f.host.due = true
	f.u.Check(ctx, true)
	f.u.Advance(ctx)
	before := f.wantState(api.UpdateWaiting, api.UpdateReasonBeforeBackup)
	f.u.mu.Lock()
	forced, next := f.u.st.Forced, f.u.st.NextAttempt
	f.u.mu.Unlock()
	// The console now answers with a bad signature, twice, under another version.
	raw, _ := manifestFor("0.6.0", f.msi).Marshal()
	f.console.set(func(c *fakeConsole) {
		c.resp = &api.ReleaseResponse{Version: "0.6.0", Manifest: raw, Signature: "ed25519:0000000000000000:AAAA"}
	})
	f.u.Check(ctx, false)
	f.clock.Add(2 * time.Hour)
	f.u.Check(ctx, false)
	after := f.wantState(api.UpdateWaiting, api.UpdateReasonBeforeBackup)
	if after.TargetVersion != testTarget || !after.Since.Equal(before.Since) || after.Attempt != before.Attempt {
		t.Fatalf("the status changed: %+v -> %+v", *before, *after)
	}
	f.u.mu.Lock()
	if f.u.target == nil || f.u.st.Forced != forced || !f.u.st.NextAttempt.Equal(next) {
		t.Fatalf("an unverified answer reset the verified attempt: target %v forced %q next %v", f.u.target != nil, f.u.st.Forced, f.u.st.NextAttempt)
	}
	f.u.mu.Unlock()
	// The verified target still goes ahead (forced: the window is ignored).
	f.host.due = false
	f.u.Advance(ctx)
	f.wantState(api.UpdateInstalling, "")
	_ = release.Product
}
