package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/config"
	"github.com/c2tech-sys/cryobackup/internal/api"
)

// Rule A (persist first, then act) and rule B (never clear on an unproven
// error), third security review.

// failWrites makes writes to the files named fail until the returned
// function is called (and at the end of the test).
func failWrites(t *testing.T, names ...string) (restore func()) {
	t.Helper()
	var mu sync.Mutex
	on := true
	writeFile = func(path string, data []byte, perm os.FileMode) error {
		mu.Lock()
		fail := on && slices.Contains(names, filepath.Base(path))
		mu.Unlock()
		if fail {
			return errors.New("injected write failure")
		}
		return config.WriteFileAtomic(path, data, perm)
	}
	restore = func() {
		mu.Lock()
		on = false
		mu.Unlock()
	}
	t.Cleanup(func() { writeFile = config.WriteFileAtomic })
	return restore
}

// A: the old agent writes the rollback's outcome to state.json before it
// clears the record or deletes anything; a failed write keeps everything,
// and the repeat reports it once.
func TestReportIsPersistedBeforeTheRecordIsCleared(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	f.setPhase(PhaseRolledBack, func(h *Handoff) { h.Reason = api.UpdateReasonNotConfirmed })
	id := f.record().ID
	restore := failWrites(t, fileState)
	f.u.PollInstall(context.Background())
	if !fileExists(f.paths.Handoff()) || len(f.tasks.live()) != 2 || !f.host.isHeld() {
		t.Fatalf("a failed state write cleared things: record %v tasks %v held %v", fileExists(f.paths.Handoff()), f.tasks.live(), f.host.isHeld())
	}
	f.u.mu.Lock()
	_, recorded := f.u.st.RolledBack[testTarget]
	f.u.mu.Unlock()
	if recorded && f.ev.count(EventRolledBack) != 0 {
		t.Fatal("reported a rollback that was not persisted")
	}
	restore()
	f.u.PollInstall(context.Background())
	f.wantState(api.UpdateRolledBack, api.UpdateReasonNotConfirmed)
	if fileExists(f.paths.Handoff()) || len(f.tasks.live()) != 0 || f.host.isHeld() || f.ev.count(EventRolledBack) != 1 {
		t.Fatalf("after the retry: record %v tasks %v held %v events %v", fileExists(f.paths.Handoff()), f.tasks.live(), f.host.isHeld(), f.ev.ids())
	}
	// A restart in which the record was left (a crash after the state was
	// written) reports nothing twice.
	_ = writeJSON(f.paths.Handoff(), Handoff{ID: id, Phase: PhaseRolledBack, From: testRunning, To: testTarget, Reason: api.UpdateReasonNotConfirmed})
	f.restart(testRunning)
	f.u.Startup(context.Background())
	if f.ev.count(EventRolledBack) != 1 || fileExists(f.paths.Handoff()) {
		t.Fatalf("a repeated report: events %v record %v", f.ev.ids(), fileExists(f.paths.Handoff()))
	}
}

// A: the guard writes rolled_back before it deletes the tasks; a write that
// fails keeps the tasks and rolling_back for the next run.
func TestGuardPersistsTheOutcomeBeforeDeletingTheTasks(t *testing.T) {
	f, _, _, o := handedOff(t)
	id := f.record().ID
	f.clock.Add(31 * time.Minute)
	var mu sync.Mutex
	writes := 0
	writeFile = func(path string, data []byte, perm os.FileMode) error {
		if filepath.Base(path) == fileHandoff {
			mu.Lock()
			writes++
			n := writes
			mu.Unlock()
			if n > 1 { // rolling_back is written; the outcome is not
				return errors.New("injected write failure")
			}
		}
		return config.WriteFileAtomic(path, data, perm)
	}
	t.Cleanup(func() { writeFile = config.WriteFileAtomic })
	out, err := RunGuard(context.Background(), o, id)
	if err == nil || out != GuardFailed {
		t.Fatalf("%s, %v", out, err)
	}
	if f.record().Phase != PhaseRollingBack || len(f.tasks.live()) != 2 || f.ev.count(EventRolledBack) != 0 {
		t.Fatalf("phase %s tasks %v events %v", f.record().Phase, f.tasks.live(), f.ev.ids())
	}
	writeFile = config.WriteFileAtomic
	if out, err := RunGuard(context.Background(), o, id); out != GuardRolledBack || err != nil {
		t.Fatalf("the next run: %s, %v", out, err)
	}
	if f.record().Phase != PhaseRolledBack || len(f.tasks.live()) != 0 {
		t.Fatal("the next run did not finish the job")
	}
}

// A: the hand-off does not create its tasks unless installing is persisted.
func TestHandoffNeedsItsStatusPersisted(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.u.Check(ctx, false)
	restore := failWrites(t, fileState)
	f.u.Advance(ctx)
	restore()
	if len(f.tasks.created) != 0 || fileExists(f.paths.Handoff()) || f.host.isHeld() {
		t.Fatalf("tasks %v record %v held %v", f.tasks.created, fileExists(f.paths.Handoff()), f.host.isHeld())
	}
}

// B: an I/O error reading the record proves nothing: it is kept and looked at
// again; a record that does not parse is removed only by the dedicated check
// (read again under the lock), never by a clear for an id.
func TestIOErrorsNeverClearTheRecord(t *testing.T) {
	f := newFixture(t)
	if err := os.Mkdir(f.paths.Handoff(), 0o700); err != nil { // reading it fails, and it is not a parse error
		t.Fatal(err)
	}
	f.u.Startup(context.Background())
	if !fileExists(f.paths.Handoff()) {
		t.Fatal("an unreadable record was removed")
	}
	f.u.mu.Lock()
	retry := f.u.retryStartup
	f.u.mu.Unlock()
	if !retry {
		t.Fatal("Startup does not look again after an I/O error")
	}
	_ = os.Remove(f.paths.Handoff())
	_ = os.WriteFile(f.paths.Handoff(), []byte("{not json"), 0o600)
	if err := f.paths.clearRecord(context.Background(), "00000000000000aa", phasesTerminal); !errors.Is(err, errParse) || !fileExists(f.paths.Handoff()) {
		t.Fatalf("clearRecord on an unparsable record: %v (exists %v)", err, fileExists(f.paths.Handoff()))
	}
	if removed, err := f.paths.removeUnparsable(context.Background()); !removed || err != nil || fileExists(f.paths.Handoff()) {
		t.Fatalf("removeUnparsable: %v %v", removed, err)
	}
	// A record that parses is never removed by it.
	_ = writeJSON(f.paths.Handoff(), Handoff{ID: "00000000000000aa", Phase: PhaseInstalled})
	if removed, _ := f.paths.removeUnparsable(context.Background()); removed || !fileExists(f.paths.Handoff()) {
		t.Fatal("a valid record was removed")
	}
}

// 2: msiexec 0, 3010 and 1641 are success; with the new version running the
// record is awaiting its confirmation, and the guard task stays until the
// first accepted check-in.
func TestRebootCodesAreSuccessAndTheGuardStaysArmed(t *testing.T) {
	for _, code := range []int{0, 3010, 1641} {
		f, r, _, o := handedOff(t)
		r.answer = func(string, []string) (int, error) { return code, nil }
		if err := RunInstall(context.Background(), o, f.record().ID); err != nil {
			t.Fatal(err)
		}
		if h := f.record(); h.Phase != PhaseInstalled || *h.InstallExitCode != code {
			t.Fatalf("exit %d: %+v", code, h)
		}
		f.restart(testTarget)
		f.u.Startup(context.Background())
		if len(f.tasks.live()) != 2 {
			t.Fatalf("exit %d: the guard task went before a check-in: %v", code, f.tasks.live())
		}
		f.u.CheckedIn(f.u.Status())
		f.wantState(api.UpdateUpdated, "")
	}
	// install_failed with the new version running: not cleared, confirmed.
	f := newFixture(t)
	f.toInstalling()
	f.installFailed(1603)
	f.restart(testTarget)
	f.u.Startup(context.Background())
	if !fileExists(f.paths.Handoff()) || len(f.tasks.live()) != 2 {
		t.Fatal("the running target's record or guard task was cleared before its check-in")
	}
	f.u.CheckedIn(f.u.Status())
	f.wantState(api.UpdateUpdated, "")
}

// 3: a confirmation that cannot be written is tried again at the next
// check-in; only a record that is gone or another hand-off's ends the wait.
func TestConfirmRetriesAfterAWriteFailure(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	f.restart(testTarget)
	f.u.Startup(context.Background())
	restore := failWrites(t, fileHandoff)
	f.u.CheckedIn(f.u.Status())
	restore()
	f.wantState(api.UpdateInstalling, "")
	if f.u.confirming == nil {
		t.Fatal("a write failure ended the confirmation")
	}
	f.u.CheckedIn(f.u.Status())
	f.wantState(api.UpdateUpdated, "")
	// The status write fails after the record says confirmed: the record
	// stays, the next check-in finishes.
	f2 := newFixture(t)
	f2.toInstalling()
	f2.restart(testTarget)
	f2.u.Startup(context.Background())
	restore = failWrites(t, fileState)
	f2.u.CheckedIn(f2.u.Status())
	restore()
	if h := f2.record(); h.Phase != PhaseConfirmed || len(f2.tasks.live()) != 2 {
		t.Fatalf("phase %s tasks %v", h.Phase, f2.tasks.live())
	}
	f2.u.CheckedIn(nil)
	f2.wantState(api.UpdateUpdated, "")
	if fileExists(f2.paths.Handoff()) || f2.ev.count(EventUpdated) != 1 {
		t.Fatalf("record %v events %v", fileExists(f2.paths.Handoff()), f2.ev.ids())
	}
	// Another hand-off's record: the wait ends.
	f3 := newFixture(t)
	f3.toInstalling()
	f3.restart(testTarget)
	f3.u.Startup(context.Background())
	_ = writeJSON(f3.paths.Handoff(), Handoff{ID: "00000000000000dd", Phase: PhaseInstalled, From: testRunning, To: testTarget})
	f3.u.CheckedIn(f3.u.Status())
	if f3.u.confirming != nil || f3.record().Phase != PhaseInstalled {
		t.Fatal("confirmed another hand-off's record")
	}
}

// 5: a guard that crashed mid-rollback is ended from the new version's
// confirmation path too, which then confirms.
func TestConfirmEndsAnAbandonedRollback(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	f.setPhase(PhaseRollingBack, func(h *Handoff) { h.GuardAttempts, h.Reason = 1, api.UpdateReasonNotConfirmed })
	f.restart(testTarget)
	f.u.Startup(context.Background())
	f.u.CheckedIn(f.u.Status())
	if f.record().Phase != PhaseRollingBack {
		t.Fatal("a fresh rollback was ended")
	}
	f.clock.Add(staleRollback + time.Minute)
	f.u.CheckedIn(f.u.Status()) // ends it as guard_failed
	f.u.CheckedIn(f.u.Status()) // confirms
	f.wantState(api.UpdateUpdated, "")
}
