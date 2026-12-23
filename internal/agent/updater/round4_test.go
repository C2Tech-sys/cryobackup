package updater

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

// Round 4 of the security review.

// 1. A second outcome of the same hand-off is reported too (the marker is
// id + phase), and a rolled_back outcome always records the no-retry rule.
func TestSecondOutcomeOfTheSameHandoffIsReported(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	f.installFailed(1603)
	h := f.record()
	f.u.mu.Lock()
	f.u.st.Handoff = reportKey(h) // install_failed reported, its clear did not happen
	f.u.mu.Unlock()
	f.setPhase(PhaseRolledBack, func(r *Handoff) { r.Reason = api.UpdateReasonInstallFailed })
	f.u.PollInstall(context.Background())
	f.wantState(api.UpdateRolledBack, api.UpdateReasonInstallFailed)
	if _, ok := f.u.st.RolledBack[testTarget]; !ok || fileExists(f.paths.Handoff()) {
		t.Fatalf("rolled_back after install_failed: record %v, no-retry %v", fileExists(f.paths.Handoff()), f.u.st.RolledBack)
	}
}

// 2. A record that moved to another phase of the same hand-off while it was
// being cleared is left for the next poll.
func TestClearThatLostARaceEndsNothing(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	f.installFailed(1603)
	r := f.record()
	f.setPhase(PhaseRollingBack, func(h *Handoff) { h.GuardAttempts = 1 }) // the guard moved it meanwhile
	f.u.reportOld(context.Background(), r)
	if !f.host.isHeld() || len(f.tasks.live()) != 2 || f.record().Phase != PhaseRollingBack {
		t.Fatalf("held %v tasks %v phase %s", f.host.isHeld(), f.tasks.live(), f.record().Phase)
	}
}

// 3. While the record could not be read, nothing is checked, advanced or
// handed off; and a hand-off never replaces a live or unreadable record.
func TestUnreadRecordBlocksANewHandoff(t *testing.T) {
	f := newFixture(t)
	_ = os.Mkdir(f.paths.Handoff(), 0o700) // unreadable
	f.u.Startup(context.Background())
	f.u.Check(context.Background(), true)
	f.u.Advance(context.Background())
	if len(f.console.releaseQ) != 0 || len(f.tasks.created) != 0 {
		t.Fatal("checked or handed off with the record unread")
	}
	_ = os.Remove(f.paths.Handoff())
	// A live record of another hand-off: the new one is refused.
	_ = writeJSON(f.paths.Handoff(), Handoff{ID: "00000000000000ee", Phase: PhaseInstalled, From: "0.4.1", To: testRunning})
	f.restart(testRunning)
	f.u.Check(context.Background(), false)
	f.u.Advance(context.Background())
	if len(f.tasks.created) != 0 || f.record().ID != "00000000000000ee" {
		t.Fatal("a live record was replaced")
	}
}

// 4. A rollback whose msiexec asked for a restart is kept until after it,
// whichever version runs, then reported.
func TestRollbackWaitingForARestartIsKept(t *testing.T) {
	for _, running := range []string{testRunning, testTarget} {
		f := newFixture(t)
		f.toInstalling()
		f.host.Release()
		f.setPhase(PhaseRolledBack, func(h *Handoff) {
			h.Reason, h.UninstallExitCode, h.ReinstallExitCode = api.UpdateReasonNotConfirmed, ptr(0), ptr(1641)
		})
		f.restart(running)
		f.u.Startup(context.Background())
		f.u.CheckedIn(f.u.Status())
		f.u.PollInstall(context.Background())
		if !fileExists(f.paths.Handoff()) || f.record().Phase != PhaseRolledBack {
			t.Fatalf("%s: the record was acted on before the restart", running)
		}
		if s := f.status(); s != nil && (s.State == api.UpdateUpdated || s.State == api.UpdateRolledBack) {
			t.Fatalf("%s: reported %s before the restart", running, s.State)
		}
		asked := len(f.console.releaseQ)
		f.u.Check(context.Background(), true)
		if len(f.console.releaseQ) != asked {
			t.Fatalf("%s: checked while waiting for the restart", running)
		}
		// The restart: the old version runs.
		f.boot = f.clock.Now().Add(time.Minute)
		f.clock.Add(2 * time.Minute)
		f.restart(testRunning)
		f.u.Startup(context.Background())
		f.wantState(api.UpdateRolledBack, api.UpdateReasonNotConfirmed)
		if fileExists(f.paths.Handoff()) {
			t.Fatal("not cleared after the restart")
		}
	}
}
