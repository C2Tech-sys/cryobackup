package updater

import (
	"context"
	"net/http"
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
		f.console.set(func(c *fakeConsole) { c.status = 0 })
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
		if n := len(f.console.releaseQ); n != 2 {
			t.Fatalf("%d release requests, want 2", n)
		}
	})
}
