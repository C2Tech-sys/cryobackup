package updater

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

// A release can be withdrawn while a device waits with it (window, busy, a
// backup about to start), up to an hour before the device's next check: the
// console is asked again before the install.
func TestAWaitingReleaseIsAskedForAgainBeforeTheInstall(t *testing.T) {
	ctx := context.Background()
	waiting := func(t *testing.T) *fixture {
		f := newFixture(t)
		f.host.window = false
		f.u.Check(ctx, false)
		f.u.Advance(ctx)
		f.wantState(api.UpdateWaiting, api.UpdateReasonWindow)
		f.clock.Add(30 * time.Minute)
		f.host.window = true
		return f
	}
	requests := func(f *fixture) int {
		f.console.mu.Lock()
		defer f.console.mu.Unlock()
		return len(f.console.releaseQ)
	}
	notInstalled := func(t *testing.T, f *fixture) {
		t.Helper()
		if fileExists(f.paths.Handoff()) || f.host.isHeld() || len(f.tasks.defs) != 0 {
			t.Fatal("handed off")
		}
	}
	t.Run("withdrawn", func(t *testing.T) {
		f := waiting(t)
		f.console.set(func(c *fakeConsole) { c.resp = nil })
		f.u.Advance(ctx)
		notInstalled(t, f)
		if s := f.status(); s != nil {
			t.Fatalf("status %+v of a release that is not offered any more", s)
		}
	})
	t.Run("the console does not answer", func(t *testing.T) {
		f := waiting(t)
		f.console.set(func(c *fakeConsole) { c.status = http.StatusServiceUnavailable })
		f.u.Advance(ctx)
		notInstalled(t, f)
		since := f.wantState(api.UpdatePending, "").Since // the wait for the window is over
		// One question every five minutes, not one per step, and one line for each.
		for range 20 {
			f.clock.Add(time.Minute)
			f.u.Advance(ctx)
		}
		notInstalled(t, f)
		if n := requests(f); n < 5 || n > 7 {
			t.Fatalf("%d release requests in 20 minutes", n)
		} else if l := strings.Count(f.log.String(), "level=WARN"); l != n-1 {
			t.Fatalf("%d warnings for %d questions without an answer", l, n-1)
		}
		if s := f.wantState(api.UpdatePending, ""); !s.Since.Equal(since) || s.Attempt != 1 {
			t.Fatalf("the status moved: %+v", *s)
		}
		f.host.window = false
		f.u.Advance(ctx)
		f.wantState(api.UpdateWaiting, api.UpdateReasonWindow)
		f.host.window = true
		f.console.set(func(c *fakeConsole) { c.status = 0 })
		f.clock.Add(5 * time.Minute)
		f.u.Advance(ctx)
		f.wantState(api.UpdateInstalling, "")
	})
	t.Run("another release is offered", func(t *testing.T) {
		f := waiting(t)
		msi := msiBytes(t, "0.5.9", 300_000)
		f.console.offer(t, f.key, manifestFor("0.5.9", msi), msi)
		f.u.Advance(ctx)
		notInstalled(t, f)
		f.u.Advance(ctx)
		if s := f.wantState(api.UpdateInstalling, ""); s.TargetVersion != "0.5.9" {
			t.Fatalf("installs %s", s.TargetVersion)
		}
	})
	t.Run("still offered", func(t *testing.T) {
		f := waiting(t)
		f.u.Advance(ctx)
		f.wantState(api.UpdateInstalling, "")
		if f.u.st.Forced != "" {
			t.Fatal("asking again forced the release past the window")
		}
		if n := requests(f); n != 2 {
			t.Fatalf("%d release requests, want 2", n)
		}
	})
	t.Run("a wait that ends between two questions", func(t *testing.T) {
		f := waiting(t)
		f.u.mu.Lock()
		f.u.st.Status.Attempt = 3
		f.u.mu.Unlock()
		f.console.set(func(c *fakeConsole) { c.status = http.StatusServiceUnavailable })
		f.u.Advance(ctx) // asked, no answer
		f.host.busy = true
		f.clock.Add(time.Minute)
		f.u.Advance(ctx)
		f.wantState(api.UpdateWaiting, api.UpdateReasonBusy)
		f.host.busy = false
		f.clock.Add(time.Minute)
		f.u.Advance(ctx)
		if s := f.wantState(api.UpdatePending, ""); s.Attempt != 3 || requests(f) != 2 {
			t.Fatalf("attempt %d, %d release requests", s.Attempt, requests(f))
		}
	})
	t.Run("a failed hourly check is logged", func(t *testing.T) {
		f := waiting(t)
		f.console.set(func(c *fakeConsole) { c.status = http.StatusServiceUnavailable })
		f.u.Check(ctx, false)
		if !strings.Contains(f.log.String(), "release check failed") {
			t.Fatalf("log:\n%s", f.log)
		}
	})
	t.Run("the agent stops", func(t *testing.T) {
		f := waiting(t)
		stopped, cancel := context.WithCancel(ctx)
		cancel()
		f.u.Advance(stopped)
		notInstalled(t, f)
		if strings.Contains(f.log.String(), "level=WARN") {
			t.Fatalf("a stop is no answer of the console:\n%s", f.log)
		}
	})
	t.Run("Update now ignores the window", func(t *testing.T) {
		f := waiting(t)
		f.host.window = false
		f.u.Check(ctx, true)
		f.u.Advance(ctx)
		f.wantState(api.UpdateInstalling, "")
	})
	t.Run("the clock was set back", func(t *testing.T) {
		f := waiting(t)
		f.clock.Add(-2 * time.Hour)
		f.console.set(func(c *fakeConsole) { c.resp = nil })
		f.u.Advance(ctx)
		notInstalled(t, f)
	})
	t.Run("the same version with another file", func(t *testing.T) {
		f := waiting(t)
		msi := msiBytes(t, testTarget, 200_000)
		f.console.offer(t, f.key, manifestFor(testTarget, msi), msi)
		f.u.Advance(ctx)
		notInstalled(t, f)
		f.u.Advance(ctx)
		f.wantState(api.UpdateInstalling, "")
		if h := f.record(); h.MSISHA256 != sha(msi) {
			t.Fatal("installs the file that is not offered any more")
		}
	})
	// What fails after the second question is recorded like any other failed
	// attempt: a reason, one event, a backoff, no attempt per minute.
	for name, c := range map[string]struct {
		breakIt func(f *fixture)
		reason  api.UpdateReason
	}{
		"no rollback copy": {func(f *fixture) { _ = os.RemoveAll(f.paths.CurrentDir()) }, api.UpdateReasonInternal},
		"guard task":       {func(f *fixture) { f.tasks.failOn = TaskGuard }, api.UpdateReasonInternal},
		"install task":     {func(f *fixture) { f.tasks.failOn = TaskInstall }, api.UpdateReasonInternal},
		"staged MSI damaged": {func(f *fixture) {
			if err := os.WriteFile(f.paths.Staged(testMSIName), []byte("damaged"), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, api.UpdateReasonHashMismatch},
	} {
		t.Run("a failed hand-off: "+name, func(t *testing.T) {
			f := waiting(t)
			c.breakIt(f)
			for range 10 {
				f.u.Advance(ctx)
				f.clock.Add(time.Minute)
			}
			f.wantState(api.UpdateFailed, c.reason)
			f.u.mu.Lock()
			next := f.u.st.NextAttempt
			f.u.mu.Unlock()
			if n := requests(f); n != 2 || f.ev.count(EventFailed) != 1 || next.IsZero() {
				t.Fatalf("%d release requests, events %v, next attempt %v", n, f.ev.ids(), next)
			}
			if f.host.isHeld() {
				t.Fatal("backups are still held")
			}
		})
	}
}
