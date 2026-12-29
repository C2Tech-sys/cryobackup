package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

// Security review findings on UP-D (folded in): the guard's deadline, a
// guard that gives up, unverified console text, and the hand-off state as one
// record under one OS lock (findings a-d of the second review).

// sleepClock is the guard's Sleep on the fixture's clock.
func sleepClock(f *fixture) func(context.Context, time.Duration) error {
	return func(_ context.Context, d time.Duration) error { f.clock.Add(d); return nil }
}

// The deadline is whole seconds, the trigger is exactly it and repeats, and
// a guard run that fires a fraction early still rolls back.
func TestGuardFiringJustBeforeTheDeadlineStillRollsBack(t *testing.T) {
	f := newFixture(t)
	f.clock.now = t0.Add(123456789 * time.Nanosecond) // the hand-off at a fraction of a second
	f.toInstalling()
	h := f.record()
	if !h.Deadline.Equal(h.Deadline.Truncate(time.Second)) || !h.HandoffAt.Equal(h.HandoffAt.Truncate(time.Second)) {
		t.Fatalf("hand-off times are not whole seconds: %v %v", h.HandoffAt, h.Deadline)
	}
	g := f.tasks.defs[TaskGuard]
	if !g.At.Equal(h.Deadline) || g.RepeatEvery != GuardRepeat {
		t.Fatalf("guard task %+v, want At = the deadline, repeating", g)
	}
	x := string(taskXML(g))
	if !strings.Contains(x, "<Repetition><Interval>PT10M</Interval>") ||
		!strings.Contains(x, "<StartBoundary>"+h.Deadline.Local().Format("2006-01-02T15:04:05-07:00")+"</StartBoundary>") {
		t.Fatalf("guard task XML:\n%s", x)
	}
	o := InstallOptions{Paths: f.paths, Runner: &fakeRunner{}, Tasks: f.tasks, Service: &fakeService{}, Clock: f.clock.Now,
		Event: f.ev.add, Sleep: sleepClock(f)}
	f.clock.now = h.Deadline.Add(-500 * time.Millisecond) // the trigger fired half a second early
	if out, err := RunGuard(context.Background(), o, h.ID); out != GuardRolledBack || err != nil {
		t.Fatalf("a run 0.5 s before the deadline: %s, %v (it must wait and roll back)", out, err)
	}
	// Far from the deadline (the boot trigger) it does not wait.
	f2 := newFixture(t)
	f2.toInstalling()
	slept := false
	o2 := InstallOptions{Paths: f2.paths, Runner: &fakeRunner{}, Tasks: f2.tasks, Service: &fakeService{}, Clock: f2.clock.Now,
		Sleep: func(context.Context, time.Duration) error { slept = true; return nil }}
	f2.clock.Add(10 * time.Minute)
	if out, _ := RunGuard(context.Background(), o2, f2.record().ID); out != GuardEarly || slept {
		t.Fatalf("20 minutes early: %s (slept %v)", out, slept)
	}
	// A rounded trigger never comes before the instant it stands for.
	at := time.Date(2026, 12, 22, 10, 0, 0, 400_000_000, time.Local)
	if !strings.Contains(string(taskXML(TaskDef{Exe: "x", At: at})), "2026-12-22T10:00:01") {
		t.Fatal("a fractional time is not rounded up")
	}
}

// (d) The guard decides on the record as it is after its wait: a
// confirmation (or a new hand-off) during the wait is never rolled back.
func TestGuardRereadsTheRecordAfterItsWait(t *testing.T) {
	f, r, _, o := handedOff(t)
	h := f.record()
	f.clock.now = h.Deadline.Add(-time.Minute)
	o.Sleep = func(_ context.Context, d time.Duration) error {
		f.setPhase(PhaseConfirmed, nil) // the new version checks in during the wait
		f.clock.Add(d)
		return nil
	}
	if out, err := RunGuard(context.Background(), o, h.ID); out != GuardConfirmed || err != nil || len(r.calls) != 0 {
		t.Fatalf("%s, %v, calls %q: rolled back a confirmed update", out, err, r.calls)
	}
	// A new hand-off replaced the record during the wait.
	f2, r2, _, o2 := handedOff(t)
	h2 := f2.record()
	f2.clock.now = h2.Deadline.Add(-time.Minute)
	o2.Sleep = func(_ context.Context, d time.Duration) error {
		n := h2
		n.ID, n.Deadline = "00000000000000bb", h2.Deadline.Add(time.Hour)
		_ = f2.paths.withLock(context.Background(), func() error { return writeJSON(f2.paths.Handoff(), n) })
		f2.clock.Add(d)
		return nil
	}
	if out, _ := RunGuard(context.Background(), o2, h2.ID); out != GuardNothing || len(r2.calls) != 0 || f2.record().Phase != PhaseInstalling {
		t.Fatalf("%s, calls %q: acted on another hand-off", out, r2.calls)
	}
}

// (c) A record of an earlier hand-off never steers a new one: the new
// hand-off replaces it with its own id, and a task of the earlier one does
// nothing.
func TestStaleRecordWithAnotherIDIsIgnoredAndReplaced(t *testing.T) {
	f := newFixture(t)
	stale := Handoff{ID: "00000000000000cc", Phase: PhaseGuardFailed, From: testRunning, To: testTarget, Reason: api.UpdateReasonNotConfirmed,
		GuardAttempts: 3, Deadline: t0.Add(-time.Hour)}
	_ = writeJSON(f.paths.Handoff(), stale)
	f.toInstalling()
	h := f.record()
	if h.ID == stale.ID || h.Phase != PhaseInstalling || h.GuardAttempts != 0 || h.Reason != "" {
		t.Fatalf("the new hand-off kept the stale record: %+v", h)
	}
	r := &fakeRunner{}
	o := InstallOptions{Paths: f.paths, Runner: r, Tasks: f.tasks, Service: &fakeService{}, Clock: f.clock.Now, Sleep: sleepClock(f)}
	f.clock.Add(31 * time.Minute)
	if out, _ := RunGuard(context.Background(), o, stale.ID); out != GuardNothing || len(r.calls) != 0 || len(f.tasks.live()) != 2 {
		t.Fatalf("a guard of the stale id: %s, calls %q, tasks %v", out, r.calls, f.tasks.live())
	}
	if err := RunInstall(context.Background(), o, stale.ID); err != nil || len(r.calls) != 0 {
		t.Fatalf("an install task of the stale id ran: %q", r.calls)
	}
}

// (a) Checking the lock never removes anything, and an agent never takes a
// live guard's claim: while another actor holds the OS lock, the agent's
// transitions wait and give up, and the record stays.
func TestAgentNeverBreaksALiveGuardsLock(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	f.setPhase(PhaseInstalled, nil)
	h := f.record()
	f.restart(testTarget)
	held := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- f.paths.withLock(context.Background(), func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	f.u.Startup(context.Background())
	f.u.CheckedIn(f.u.Status())
	if got := f.record(); got.Phase != PhaseInstalled || got.ID != h.ID {
		t.Fatalf("the record changed while another actor held the lock: %+v", got)
	}
	if !fileExists(f.paths.Lock()) {
		t.Fatal("the lock file was removed")
	}
	f.wantState(api.UpdateInstalling, "")
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.u.CheckedIn(f.u.Status())
	f.wantState(api.UpdateUpdated, "")
}

// Two actors contending: every transition is a compare-and-swap under the
// lock, so of many concurrent moves from the same phase exactly one wins.
func TestTransitionsUnderContentionAreExclusive(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	id := f.record().ID
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			next := PhaseInstalled
			if i%2 == 1 {
				next = PhaseRollingBack
			}
			_, _, err := f.paths.transition(context.Background(), id, []Phase{PhaseInstalling}, time.Now(), func(h *Handoff) error {
				h.Phase = next
				time.Sleep(5 * time.Millisecond) // hold the lock a while
				return nil
			})
			if err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			} else if !errors.Is(err, errNoMatch) {
				t.Errorf("transition: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d transitions from installing won, want exactly 1", wins)
	}
	// A wait for a held lock ends with ErrLockBusy, never by breaking it.
	release := make(chan struct{})
	held := make(chan struct{})
	go func() {
		_ = f.paths.withLock(context.Background(), func() error { close(held); <-release; return nil })
	}()
	<-held
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := f.paths.withLock(ctx, func() error { return nil }); !errors.Is(err, ErrLockBusy) {
		t.Fatalf("a second holder: %v, want ErrLockBusy", err)
	}
	close(release)
}

// A crash in the middle of a write leaves a temporary file; the record is the
// last complete one, and the next start sweeps the temporary file away.
func TestCrashMidTransitionLeavesTheLastCompleteRecord(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	h := f.record()
	tmp := filepath.Join(f.paths.Layout.UpdateDir(), ".tmp-12345")
	if err := os.WriteFile(tmp, []byte(`{"id":"`+h.ID+`","phase":"confirm`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := f.record(); got.Phase != PhaseInstalling || got.ID != h.ID {
		t.Fatalf("record %+v after a half-written temporary file", got)
	}
	f.host.Release()
	f.restart(testRunning)
	f.u.Startup(context.Background())
	if fileExists(tmp) {
		t.Fatal("the temporary file is left")
	}
	f.wantState(api.UpdateInstalling, "")
	if !f.host.isHeld() {
		t.Fatal("the old agent does not hold its runs during its hand-off")
	}
	// A record that does not parse is removed, not trusted.
	_ = os.WriteFile(f.paths.Handoff(), []byte("{"), 0o600)
	f.restart(testRunning)
	f.u.Startup(context.Background())
	if fileExists(f.paths.Handoff()) {
		t.Fatal("an unparsable record is left")
	}
}

// A guard that gives up leaves guard_failed; the old agent reports it (failed,
// with the reason), clears it, and stays updatable.
func TestGuardThatGivesUpLeavesTheAgentUpdatable(t *testing.T) {
	f, r, _, o := handedOff(t)
	r.answer = func(_ string, args []string) (int, error) {
		if args[0] == "/i" {
			return 1603, nil
		}
		return 0, nil
	}
	id := f.record().ID
	f.clock.Add(31 * time.Minute)
	for i := 0; i < maxGuardAttempts; i++ {
		_, _ = RunGuard(context.Background(), o, id)
	}
	if f.record().Phase != PhaseGuardFailed || len(f.tasks.live()) != 0 {
		t.Fatalf("phase %s tasks %v", f.record().Phase, f.tasks.live())
	}
	// The old version runs (Windows Installer left it, or an operator fixed it).
	f.host.Release()
	f.restart(testRunning)
	f.u.Startup(context.Background())
	f.wantState(api.UpdateFailed, api.UpdateReasonNotConfirmed)
	if fileExists(f.paths.Handoff()) || f.host.isHeld() {
		t.Fatal("the guard_failed record is left, or the runs held")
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

// The old agent still running when the guard gives up reports it at its next
// poll and lets runs start again.
func TestGuardGivingUpWhileTheOldAgentRuns(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	f.installFailed(1603)
	f.setPhase(PhaseRollingBack, func(h *Handoff) { h.GuardAttempts = 3 })
	f.u.PollInstall(context.Background())
	f.wantState(api.UpdateInstalling, "") // the guard is at work: wait
	f.setPhase(PhaseGuardFailed, func(h *Handoff) { h.GuardStep, h.GuardExitCode = "reinstall", 1603 })
	f.u.PollInstall(context.Background())
	s := f.wantState(api.UpdateFailed, api.UpdateReasonInstallFailed)
	if s.InstallExitCode == nil || *s.InstallExitCode != 1603 || f.host.isHeld() || fileExists(f.paths.Handoff()) {
		t.Fatalf("status %+v held %v", *s, f.host.isHeld())
	}
}

// (b) guard_failed with the NEW version running: it confirms (its MSI
// becomes the rollback copy) and reports the failed rollback separately.
func TestNewVersionConfirmsAfterTheGuardGaveUp(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	f.setPhase(PhaseGuardFailed, func(h *Handoff) {
		h.Reason, h.GuardAttempts, h.GuardStep, h.GuardExitCode = api.UpdateReasonNotConfirmed, 3, "uninstall", 1603
	})
	f.restart(testTarget)
	f.u.Startup(context.Background())
	f.wantState(api.UpdateInstalling, "")
	f.u.CheckedIn(f.u.Status())
	f.wantState(api.UpdateUpdated, "")
	if n := dirNames(t, f.paths.CurrentDir()); !slices.Equal(n, []string{testMSIName}) {
		t.Fatalf("update\\current = %v, want the confirmed version's MSI", n)
	}
	if fileExists(f.paths.Handoff()) || f.ev.count(EventGuardFailed) != 1 {
		t.Fatalf("record left %v, events %v", fileExists(f.paths.Handoff()), f.ev.ids())
	}
}

// A rolling_back record no guard comes back for is ended as guard_failed.
func TestAbandonedRollbackIsEnded(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	f.setPhase(PhaseRollingBack, func(h *Handoff) { h.GuardAttempts, h.Reason = 1, api.UpdateReasonNotConfirmed })
	f.u.PollInstall(context.Background())
	if f.record().Phase != PhaseRollingBack {
		t.Fatal("a fresh rollback was ended")
	}
	f.clock.Add(staleRollback + time.Minute)
	f.u.PollInstall(context.Background()) // ended as guard_failed
	f.u.PollInstall(context.Background()) // reported
	f.wantState(api.UpdateFailed, api.UpdateReasonNotConfirmed)
	if fileExists(f.paths.Handoff()) || f.host.isHeld() {
		t.Fatal("not cleared")
	}
}

// The same for a record written while the clock was days ahead.
func TestAbandonedRollbackFromAClockAheadIsEnded(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	f.setPhase(PhaseRollingBack, func(h *Handoff) { h.GuardAttempts, h.Reason = 1, api.UpdateReasonNotConfirmed })
	f.clock.Add(-400 * 24 * time.Hour)
	f.u.PollInstall(context.Background())
	f.clock.Add(staleRollback - time.Minute)
	f.u.PollInstall(context.Background())
	if f.record().Phase != PhaseRollingBack {
		t.Fatal("ended before its time")
	}
	f.clock.Add(2 * time.Minute)
	f.u.PollInstall(context.Background()) // ended as guard_failed
	f.u.PollInstall(context.Background()) // reported
	f.wantState(api.UpdateFailed, api.UpdateReasonNotConfirmed)
	if fileExists(f.paths.Handoff()) || f.host.isHeld() {
		t.Fatal("not cleared")
	}
}

// Each time in a record has its own window: a guard's second try, written while the clock was ahead
// once more, is not ended by the window of its first, and a rollback not by that of the install.
func TestANewTimeAheadStartsANewWindow(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.toInstalling()
	r := f.record()
	at := f.clock.Now().Add(400 * 24 * time.Hour)
	if d := f.u.recordAge(r, at); d != 0 {
		t.Fatalf("first seen: %v", d)
	}
	f.clock.Add(2 * time.Hour)
	if d := f.u.recordAge(r, at); d != 2*time.Hour {
		t.Fatalf("two hours later: %v", d)
	}
	if d := f.u.recordAge(r, at.Add(time.Minute)); d != 0 {
		t.Fatalf("a new time in the same record: %v", d)
	}
	other := r
	other.ID = "00000000000000cc"
	f.clock.Add(time.Hour)
	if d := f.u.recordAge(other, at.Add(time.Minute)); d != 0 {
		t.Fatalf("another hand-off: %v", d)
	}

	// PollInstall goes by the hand-off's time, not by the last write: writes do not prolong the hold.
	f = newFixture(t)
	f.toInstalling()
	f.clock.Add(40 * time.Minute)
	f.setPhase(PhaseInstalled, nil)
	f.clock.Add(10 * time.Minute)
	f.u.PollInstall(ctx)
	f.wantState(api.UpdateFailed, api.UpdateReasonInternal)

	// The rollback goes by the last write, not by the hand-off's time: a guard that works is left alone.
	f = newFixture(t)
	f.toInstalling()
	f.clock.Add(staleRollback)
	f.setPhase(PhaseRollingBack, func(h *Handoff) { h.GuardAttempts, h.Reason = 1, api.UpdateReasonNotConfirmed })
	f.clock.Add(time.Hour)
	f.u.PollInstall(ctx)
	if f.record().Phase != PhaseRollingBack {
		t.Fatal("a rollback written an hour ago was ended")
	}
}

// Every phase, with each version running, ends where the diagram says.
func TestEveryTerminalPhaseIsReportedAndCleared(t *testing.T) {
	exit := 1603
	cases := []struct {
		phase   Phase
		running string
		reason  api.UpdateReason
		state   api.UpdateState
		mod     func(*Handoff)
	}{
		{PhaseInstallFailed, testRunning, api.UpdateReasonInstallFailed, api.UpdateFailed, func(h *Handoff) { h.InstallExitCode, h.Reason = &exit, api.UpdateReasonInstallFailed }},
		{PhaseInstallFailed, testRunning, api.UpdateReasonInternal, api.UpdateFailed, func(h *Handoff) { h.Reason = api.UpdateReasonInternal }},
		// The new version runs: the install did not fail, the rollback did not take.
		{PhaseInstallFailed, testTarget, "", api.UpdateUpdated, func(h *Handoff) { h.InstallExitCode, h.Reason = &exit, api.UpdateReasonInstallFailed }},
		{PhaseRolledBack, testTarget, "", api.UpdateUpdated, func(h *Handoff) { h.Reason = api.UpdateReasonNotConfirmed }},
		{PhaseRolledBack, testRunning, api.UpdateReasonNotConfirmed, api.UpdateRolledBack, func(h *Handoff) { h.Reason = api.UpdateReasonNotConfirmed }},
		{PhaseGuardFailed, testRunning, api.UpdateReasonNotConfirmed, api.UpdateFailed, func(h *Handoff) { h.Reason = api.UpdateReasonNotConfirmed }},
		{PhaseConfirmed, testTarget, "", api.UpdateUpdated, nil},
		{PhaseInstalled, testTarget, "", api.UpdateUpdated, nil},
		{PhaseInstalling, testTarget, "", api.UpdateUpdated, nil},
	}
	for _, c := range cases {
		t.Run(string(c.phase)+" running "+c.running+" "+string(c.reason), func(t *testing.T) {
			f := newFixture(t)
			f.toInstalling()
			if c.phase != PhaseInstalling {
				f.setPhase(c.phase, c.mod)
			}
			f.host.Release()
			f.restart(c.running)
			f.u.Startup(context.Background())
			f.u.CheckedIn(f.u.Status())
			f.wantState(c.state, c.reason)
			if fileExists(f.paths.Handoff()) || f.host.isHeld() || len(f.tasks.live()) != 0 {
				t.Fatalf("not cleared: record %v held %v tasks %v", fileExists(f.paths.Handoff()), f.host.isHeld(), f.tasks.live())
			}
		})
	}
	// A record for versions this agent is neither: cleared at start.
	f := newFixture(t)
	f.toInstalling()
	f.restart("0.3.0")
	f.u.Startup(context.Background())
	if fileExists(f.paths.Handoff()) {
		t.Fatal("a foreign record is left")
	}
}

// Unverified console text never reaches the log, the Event Log or the state.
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
	if !strings.Contains(strings.Join(f.ev.lines, "\n"), "release "+unverifiedVersion+" (unverified) failed: signature_invalid") {
		t.Fatalf("events %q", f.ev.lines)
	}
	// Inside its own backoff it is not logged again.
	f.u.Check(context.Background(), false)
	if f.ev.count(EventFailed) != 1 {
		t.Fatalf("events %v", f.ev.ids())
	}
}

// A release that does not verify is reported although the last update went well:
// the device page must not go on saying "updated" (updates lab drill, step 5a).
func TestUnverifiedReleaseIsReportedAfterAFinishedUpdate(t *testing.T) {
	const bad = "0.6.0"
	for _, tc := range []struct {
		name     string
		state    api.UpdateState
		reason   api.UpdateReason
		target   string
		reported bool
		want     bool
	}{
		{"updated", api.UpdateUpdated, "", testTarget, true, true},
		{"rolled back", api.UpdateRolledBack, api.UpdateReasonNotConfirmed, testTarget, true, true},
		{"updated, not yet reported", api.UpdateUpdated, "", testTarget, false, false},
		{"another version failed", api.UpdateFailed, api.UpdateReasonHashMismatch, testTarget, true, false},
		{"another version waits", api.UpdateWaiting, api.UpdateReasonWindow, testTarget, true, false},
		{"the same version rolled back", api.UpdateRolledBack, api.UpdateReasonNotConfirmed, bad, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			f.u.mu.Lock()
			f.u.setLocked(tc.target, tc.state, tc.reason, 1, nil)
			f.u.mu.Unlock()
			if tc.reported {
				f.u.CheckedIn(f.u.Status())
			}
			raw, _ := manifestFor(bad, f.msi).Marshal()
			f.console.set(func(c *fakeConsole) {
				c.resp = &api.ReleaseResponse{Version: bad, Manifest: raw, Signature: "ed25519:0000000000000000:AAAA"}
			})
			f.u.Check(ctx, true)
			if !tc.want {
				if s := f.wantState(tc.state, tc.reason); s.TargetVersion != tc.target {
					t.Fatalf("status for %s, want it kept for %s", s.TargetVersion, tc.target)
				}
				return
			}
			if s := f.wantState(api.UpdateFailed, api.UpdateReasonSignatureInvalid); s.TargetVersion != bad || s.Attempt != 1 {
				t.Fatalf("status %+v, want attempt 1 of %s", *s, bad)
			}
			// Withdrawn, and offered again inside the log's backoff: the state follows at once, the log does not repeat it.
			f.u.CheckedIn(f.u.Status())
			resp := f.console.resp
			f.console.set(func(c *fakeConsole) { c.resp = nil })
			f.u.Check(ctx, false)
			if f.status() != nil {
				t.Fatal("the failed state stays after 204")
			}
			f.console.set(func(c *fakeConsole) { c.resp = resp })
			f.u.Check(ctx, false)
			f.wantState(api.UpdateFailed, api.UpdateReasonSignatureInvalid)
			if n := f.ev.count(EventFailed); n != 1 {
				t.Fatalf("%d failed events inside the backoff, want 1", n)
			}
		})
	}
}

// A refused release is no attempt: the next refusal replaces it, and a good release of the same version starts
// at attempt 1 at once, also with a retry time left over from an earlier failure and after a restart.
func TestUnverifiedReleaseIsNoAttempt(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	offerBad := func(v, sig string) {
		raw, _ := manifestFor(v, f.msi).Marshal()
		f.console.set(func(c *fakeConsole) { c.resp = &api.ReleaseResponse{Version: v, Manifest: raw, Signature: sig} })
		f.u.Check(ctx, false)
	}
	good := f.console.resp                                                                 // testTarget, signed
	const malformed, badKey = "ed25519:0000000000000000:AAAA", "ed25519:0000000000000000:" // two reasons
	key := badKey + strings.Repeat("A", 86) + "=="
	offerBad("0.6.0", malformed)
	first := f.wantState(api.UpdateFailed, api.UpdateReasonSignatureInvalid)
	f.clock.Add(time.Minute)
	offerBad("0.6.0", malformed)
	if again := f.status(); !again.Since.Equal(first.Since) {
		t.Fatalf("the same refusal is a new state: %+v -> %+v", *first, *again)
	}
	offerBad("0.6.0", key)
	f.wantState(api.UpdateFailed, api.UpdateReasonUnknownKey) // a new reason, inside the log's backoff
	offerBad(testTarget, malformed)
	if s := f.wantState(api.UpdateFailed, api.UpdateReasonSignatureInvalid); s.TargetVersion != testTarget || s.Attempt != 1 {
		t.Fatalf("status %+v, want the newest refusal, %s", *s, testTarget)
	}
	f.u.mu.Lock()
	f.u.st.NextAttempt = f.u.now().Add(20 * time.Hour)
	f.u.saveLocked()
	f.u.mu.Unlock()
	f.restart(testRunning)
	offerBad("not a release", malformed)
	if s := f.status(); s == nil || s.TargetVersion != testTarget {
		t.Fatalf("status %+v: unverified text replaced it", s)
	}
	f.console.set(func(c *fakeConsole) { c.resp = good })
	f.u.Check(ctx, false)
	if s := f.wantState(api.UpdatePending, ""); s.TargetVersion != testTarget || s.Attempt != 1 {
		t.Fatalf("status %+v, want attempt 1 of the good release", *s)
	}
}

// The mark of a refusal ends with the next real attempt, so that attempt's backoff holds.
func TestAFailureAfterARefusalHasItsBackoff(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	good := f.console.resp
	raw, _ := manifestFor(testTarget, f.msi).Marshal()
	f.console.set(func(c *fakeConsole) {
		c.resp = &api.ReleaseResponse{Version: testTarget, Manifest: raw, Signature: "ed25519:0000000000000000:AAAA"}
	})
	f.u.Check(ctx, false)
	f.wantState(api.UpdateFailed, api.UpdateReasonSignatureInvalid)
	f.console.set(func(c *fakeConsole) { c.resp = good })
	f.u.Check(ctx, false)
	f.wantState(api.UpdatePending, "")
	f.u.mu.Lock()
	f.u.failLocked(testTarget, api.UpdateReasonHashMismatch, 1, nil)
	f.u.mu.Unlock()
	f.u.Check(ctx, false)
	f.wantState(api.UpdateFailed, api.UpdateReasonHashMismatch) // inside its backoff: left alone
	// Also when the real failure reads exactly like the refusal before it.
	f.u.mu.Lock()
	defer f.u.mu.Unlock()
	f.u.st.Unverified = true
	f.u.setLocked(testTarget, api.UpdateFailed, api.UpdateReasonHashMismatch, 1, nil)
	if f.u.st.Unverified {
		t.Fatal("a real failure still counts as a refusal")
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
	raw, _ := manifestFor("0.6.0", f.msi).Marshal()
	f.console.set(func(c *fakeConsole) {
		c.resp = &api.ReleaseResponse{Version: "0.6.0", Manifest: raw, Signature: "ed25519:0000000000000000:AAAA"}
	})
	f.u.Check(ctx, false)
	// A release-shaped version is shown, marked as the console's claim.
	if !strings.Contains(strings.Join(f.ev.lines, "\n"), "release 0.6.0 (unverified) failed: ") ||
		!strings.Contains(f.log.String(), "target=\"0.6.0 (unverified)\"") {
		t.Fatalf("not marked unverified: events %q\nlog:\n%s", f.ev.lines, f.log)
	}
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
	// The console must offer the release itself again before it is installed:
	// it may have been withdrawn.
	f.host.due = false
	f.u.Advance(ctx)
	f.wantState(api.UpdateWaiting, api.UpdateReasonBeforeBackup)
	f.console.offer(t, f.key, manifestFor(testTarget, f.msi), f.msi)
	f.clock.Add(time.Minute)
	f.u.Advance(ctx)
	f.wantState(api.UpdateInstalling, "")
}
