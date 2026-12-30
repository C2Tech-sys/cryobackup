package updater

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

// noOffer is a device with nothing to update to.
func noOffer(t *testing.T) *fixture {
	f := newFixture(t)
	f.console.set(func(c *fakeConsole) { c.resp = nil })
	return f
}

// checkTwice is two checks a grace period apart: a missing copy is reported at
// the second.
func (f *fixture) checkTwice() {
	f.u.Check(context.Background(), false)
	f.clock.Add(copyGrace)
	f.u.Check(context.Background(), false)
}

// The rollback copy can be lost long after the update that placed it (a manual
// clean-up, an antivirus quarantine). The next check says so, not the next
// update: failed with the running version as its target and Event 1038, hourly,
// until the RMM installer has placed a copy.
func TestALostRollbackCopyIsReportedAtTheNextCheck(t *testing.T) {
	ctx := context.Background()
	f := noOffer(t)
	f.u.Check(ctx, false)
	if s := f.status(); s != nil || f.ev.count(EventNoRollback) != 0 {
		t.Fatalf("with a copy: status %+v, events %v", s, f.ev.ids())
	}

	_ = emptyDir(f.paths.CurrentDir())
	f.u.Check(ctx, false)
	if s := f.status(); s != nil || f.ev.count(EventNoRollback) != 0 {
		t.Fatalf("at the first look: status %+v, events %v", s, f.ev.ids())
	}
	// The second look is early, and only one is.
	if d, after := f.u.untilNextCheck(), f.u.untilNextCheck(); d != copyGrace || after != DefaultCheckEvery {
		t.Fatalf("next checks after %s and %s", d, after)
	}
	f.clock.Add(copyGrace)
	f.u.Check(ctx, false)
	if d := f.u.untilNextCheck(); d != DefaultCheckEvery {
		t.Fatalf("reported, and the next check comes after %s", d)
	}
	s := f.wantState(api.UpdateFailed, api.UpdateReasonInternal)
	if s.TargetVersion != testRunning || s.Attempt != 1 || f.ev.count(EventNoRollback) != 1 || f.ev.count(EventFailed) != 0 {
		t.Fatalf("status %+v, events %v", *s, f.ev.ids())
	}

	// Reported, and still lost: the same status stays, also over a restart; the
	// event comes again only after an hour.
	f.u.CheckedIn(f.u.Status())
	f.clock.Add(30 * time.Minute)
	f.restart(testRunning)
	f.u.Startup(ctx)
	f.u.Check(ctx, false)
	if again := f.wantState(api.UpdateFailed, api.UpdateReasonInternal); !again.Since.Equal(s.Since) || f.ev.count(EventNoRollback) != 1 {
		t.Fatalf("status %+v (was %+v), events %v", *again, *s, f.ev.ids())
	}
	f.clock.Add(31 * time.Minute)
	f.u.Check(ctx, false)
	if f.ev.count(EventNoRollback) != 2 {
		t.Fatalf("no event after an hour: %v", f.ev.ids())
	}

	// Placed again: gone at the next check, and a new loss is loud at once.
	f.putRollbackCopy(testRunning)
	f.u.Check(ctx, false)
	if s := f.status(); s != nil {
		t.Fatalf("status %+v with the copy back", *s)
	}
	_ = emptyDir(f.paths.CurrentDir())
	f.checkTwice()
	f.wantState(api.UpdateFailed, api.UpdateReasonInternal)
	if f.ev.count(EventNoRollback) != 3 {
		t.Fatalf("the second loss is silent: %v", f.ev.ids())
	}
	// Placed before any heartbeat carried it: dropped all the same.
	f.putRollbackCopy(testRunning)
	f.u.Check(ctx, false)
	if s := f.status(); s != nil {
		t.Fatalf("status %+v with the copy back", *s)
	}
}

// What is no lost copy, and what is.
func TestWhichRollbackCopiesCountAsLost(t *testing.T) {
	name := "cryobackup-agent-" + testRunning + ".msi"
	for what, c := range map[string]struct {
		prepare func(f *fixture)
		lost    bool
	}{
		"good":                       {func(*fixture) {}, false},
		"revocation unreachable":     {func(f *fixture) { f.auth.set(name, ErrAuthenticodeIncomplete) }, false},
		"signature not valid":        {func(f *fixture) { f.auth.set(name, ErrAuthenticodeInvalid) }, true},
		"another version's MSI only": {func(f *fixture) { _ = emptyDir(f.paths.CurrentDir()); f.putRollbackCopy("0.3.9") }, true},
		"the console does not answer": {func(f *fixture) {
			_ = emptyDir(f.paths.CurrentDir())
			f.console.set(func(c *fakeConsole) { c.status = http.StatusServiceUnavailable })
		}, false},
	} {
		t.Run(what, func(t *testing.T) {
			f := noOffer(t)
			c.prepare(f)
			f.checkTwice()
			if got := f.status() != nil; got != c.lost {
				t.Fatalf("status %+v, want lost %v", f.status(), c.lost)
			}
		})
	}
}

// A result the console has not seen goes first; a new release takes over from
// the report of a lost copy and is refused at its hand-off as before.
func TestALostRollbackCopyWaitsForAnUnreportedResult(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.auth.set(testMSIName, ErrPublisherMismatch)
	f.u.Check(ctx, false)
	f.u.Advance(ctx)
	f.wantState(api.UpdateFailed, api.UpdateReasonPublisherMismatch)
	offer := f.console.resp
	f.console.set(func(c *fakeConsole) { c.resp = nil })
	_ = emptyDir(f.paths.CurrentDir())
	f.u.Check(ctx, false)
	f.wantState(api.UpdateFailed, api.UpdateReasonPublisherMismatch)
	f.u.CheckedIn(f.u.Status())
	f.checkTwice()
	if s := f.wantState(api.UpdateFailed, api.UpdateReasonInternal); s.TargetVersion != testRunning {
		t.Fatalf("status %+v", *s)
	}

	f.auth.set(testMSIName, nil)
	f.console.set(func(c *fakeConsole) { c.resp = offer })
	f.u.Check(ctx, false)
	if s := f.wantState(api.UpdatePending, ""); s.TargetVersion != testTarget || s.Attempt != 1 {
		t.Fatalf("status %+v", *s)
	}
	f.u.Advance(ctx)
	if s := f.wantState(api.UpdateFailed, api.UpdateReasonInternal); s.TargetVersion != testTarget || fileExists(f.paths.Handoff()) {
		t.Fatalf("status %+v", *s)
	}
}

// An install by the RMM: the service starts, and checks, before the installer
// has placed the copy. The old version's report ends, and none is made.
func TestTheCopyPlacedAfterTheServiceStartsIsNotReported(t *testing.T) {
	ctx := context.Background()
	f := noOffer(t)
	_ = emptyDir(f.paths.CurrentDir())
	f.checkTwice()
	f.wantState(api.UpdateFailed, api.UpdateReasonInternal)
	events := f.ev.count(EventNoRollback)
	f.clock.Add(24 * time.Hour)
	f.restart(testTarget)
	f.u.Startup(ctx)
	f.u.Check(ctx, false)
	if s := f.status(); s != nil {
		t.Fatalf("status %+v", *s)
	}
	f.putRollbackCopy(testTarget)
	f.clock.Add(copyGrace)
	f.u.Check(ctx, false)
	if s := f.status(); s != nil || f.ev.count(EventNoRollback) != events {
		t.Fatalf("status %+v, events %v", s, f.ev.ids())
	}
}

// A check that cannot tell neither reports a lost copy nor ends the report.
func TestACopyThatCannotBeCheckedChangesNothing(t *testing.T) {
	ctx := context.Background()
	name := "cryobackup-agent-" + testRunning + ".msi"
	f := noOffer(t)
	f.auth.set(name, ErrAuthenticodeInvalid)
	f.checkTwice()
	s := f.wantState(api.UpdateFailed, api.UpdateReasonInternal)
	f.u.CheckedIn(f.u.Status())
	f.auth.set(name, ErrAuthenticodeIncomplete)
	f.u.Check(ctx, false)
	f.auth.set(name, ErrAuthenticodeInvalid)
	f.u.Check(ctx, false)
	if again := f.wantState(api.UpdateFailed, api.UpdateReasonInternal); !again.Since.Equal(s.Since) || f.ev.count(EventNoRollback) != 1 {
		t.Fatalf("status %+v (was %+v), events %v", *again, *s, f.ev.ids())
	}
}

// Only a copy missing at two looks in a row is lost: a look that could not
// tell, or a check that found a release, starts over, however long ago the
// first one was.
func TestTwoLooksInARowMakeALostCopy(t *testing.T) {
	ctx := context.Background()
	name := "cryobackup-agent-" + testRunning + ".msi"
	for what, between := range map[string]func(f *fixture, offer func()){
		"unchecked": func(f *fixture, _ func()) {
			f.putRollbackCopy(testRunning)
			f.auth.set(name, ErrAuthenticodeIncomplete)
		},
		"a release": func(_ *fixture, offer func()) { offer() },
	} {
		t.Run(what, func(t *testing.T) {
			f := newFixture(t)
			resp := f.console.resp
			f.console.set(func(c *fakeConsole) { c.resp = nil })
			_ = emptyDir(f.paths.CurrentDir())
			f.u.Check(ctx, false)
			f.u.untilNextCheck()
			between(f, func() { f.console.set(func(c *fakeConsole) { c.resp = resp }) })
			f.clock.Add(copyGrace)
			f.u.Check(ctx, false)
			if d := f.u.untilNextCheck(); d != DefaultCheckEvery {
				t.Fatalf("the next check comes after %s", d)
			}
			f.console.set(func(c *fakeConsole) { c.resp = nil })
			_ = emptyDir(f.paths.CurrentDir())
			f.clock.Add(time.Hour)
			f.u.Check(ctx, false)
			if s := f.status(); s != nil || f.ev.count(EventNoRollback) != 0 {
				t.Fatalf("reported at a first look: %+v, events %v", s, f.ev.ids())
			}
		})
	}
}

// A release that does not verify is shown in place of the lost copy's report.
func TestAnUnverifiedReleaseReplacesTheLostCopyReport(t *testing.T) {
	f := newFixture(t)
	offer := f.console.resp
	f.console.set(func(c *fakeConsole) { c.resp = nil })
	_ = emptyDir(f.paths.CurrentDir())
	f.checkTwice()
	bad := *offer
	bad.Signature = strings.Replace(bad.Signature, ":", ":0", 1)
	f.console.set(func(c *fakeConsole) { c.resp = &bad })
	f.u.Check(context.Background(), false)
	if s := f.status(); s == nil || s.State != api.UpdateFailed || s.TargetVersion != testTarget {
		t.Fatalf("status %+v", s)
	}
}
