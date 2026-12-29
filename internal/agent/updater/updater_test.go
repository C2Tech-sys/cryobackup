package updater

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

func TestEvaluateOnOnlyForAReleaseWithKeysAndPublisher(t *testing.T) {
	k := newKey(t)
	keys := k.pub.String()
	cases := []struct {
		name, version, keys, publisher string
		on                             bool
		level                          string
	}{
		{"release with key and publisher", "0.4.2", keys, "C2", true, ""},
		{"no key", "0.4.2", "", "C2", false, "info"},
		{"no key, no publisher", "0.4.2", "", "", false, "info"},
		{"malformed key", "0.4.2", "cryo-release-ed25519:nothex:AAAA", "C2", false, "warning"},
		{"keys without a publisher", "0.4.2", keys, "  ", false, "warning"},
		{"development build", "dev", keys, "C2", false, "info"},
		{"git describe build", "v0.4.2-3-gabc", keys, "C2", false, "info"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr, m := Evaluate(c.version, c.keys, c.publisher)
			if m.On != c.on || m.Level != c.level {
				t.Fatalf("Evaluate = %+v, want on=%v level=%q", m, c.on, c.level)
			}
			if m.On && (len(tr.Keys) != 1 || tr.Publisher != "C2") {
				t.Fatalf("trust = %+v", tr)
			}
			if !m.On && m.Message == "" {
				t.Fatal("off without a message")
			}
			if strings.Contains(m.Message, keys) {
				t.Fatal("the message repeats a key")
			}
		})
	}
}

// The whole happy path up to the hand-off: found, downloaded, verified,
// rollback copy, guard copy, pending.json, the two tasks, installing, the hold.
func TestHappyPathHandsOffToTheTwoTasks(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.u.Check(ctx, false)
	s := f.wantState(api.UpdatePending, "")
	if s.TargetVersion != testTarget || s.Attempt != 1 {
		t.Fatalf("status %+v", *s)
	}
	if q := f.console.releaseQ; len(q) != 1 || q[0] != testRunning {
		t.Fatalf("GET /release current= %v, want [%s]", q, testRunning)
	}
	f.u.Advance(ctx)
	f.wantState(api.UpdateInstalling, "")

	staged := f.paths.Staged(testMSIName)
	if b, err := os.ReadFile(staged); err != nil || sha(b) != sha(f.msi) {
		t.Fatalf("staged MSI: %v", err)
	}
	if fileExists(f.paths.Part(testMSIName)) {
		t.Fatal("the .part file is left")
	}
	if b, err := os.ReadFile(f.paths.GuardExe()); err != nil || string(b) != "the running agent executable" {
		t.Fatalf("guard copy: %q, %v", b, err)
	}
	p := f.record()
	if p.From != testRunning || p.To != testTarget || p.MSI != staged || p.MSISHA256 != sha(f.msi) || p.Attempt != 1 ||
		!p.HandoffAt.Equal(t0) || !p.Deadline.Equal(t0.Add(30*time.Minute)) ||
		filepath.Base(p.RollbackMSI) != "cryobackup-agent-0.4.2.msi" || p.RollbackSHA256 == "" ||
		p.Phase != PhaseInstalling || !IsHandoffID(p.ID) {
		t.Fatalf("handoff.json = %+v", p)
	}
	g, ok := f.tasks.defs[TaskGuard]
	if !ok || g.Exe != f.paths.GuardExe() || !g.At.Equal(p.Deadline) || !g.AtBoot || g.AtRegistration ||
		!slices.Equal(g.Args, []string{"update-guard", "--state-dir", f.paths.Layout.Root, "--handoff", p.ID}) {
		t.Fatalf("guard task = %+v", g)
	}
	in, ok := f.tasks.defs[TaskInstall]
	if !ok || in.Exe != f.paths.GuardExe() || !in.AtRegistration || in.AtBoot || !in.At.IsZero() ||
		!slices.Equal(in.Args, []string{"update-install", "--state-dir", f.paths.Layout.Root, "--handoff", p.ID}) {
		t.Fatalf("install task = %+v", in)
	}
	if !slices.Equal(f.tasks.created, []string{TaskGuard, TaskInstall}) {
		t.Fatalf("tasks created in order %v; the guard must exist before the install starts", f.tasks.created)
	}
	if !f.host.isHeld() {
		t.Fatal("no hold: a run could start during the hand-off")
	}
	if got := f.ev.ids(); !slices.Equal(got, []int{EventFound, EventDownloaded, EventInstalling}) {
		t.Fatalf("events %v", got)
	}
	for _, l := range f.ev.lines {
		if strings.Contains(l, `\`) || strings.Contains(l, "/") {
			t.Fatalf("an Event Log line carries a path: %q", l)
		}
	}
	// A restart in the middle keeps the status (state.json).
	f.restart(testRunning)
	f.wantState(api.UpdateInstalling, "")
}

// The install starts only when the guard would survive a power cut: registered, written to the disk, then the
// install task (updates lab drill, step 7: the cut took a guard that had only been registered).
func TestGuardIsOnTheDiskBeforeTheInstallStarts(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	if want := []string{"create " + TaskGuard, "persist " + TaskGuard, "create " + TaskInstall}; !slices.Equal(f.tasks.steps, want) {
		t.Fatalf("steps %q, want %q", f.tasks.steps, want)
	}
	f = newFixture(t)
	f.tasks.persistErr = errors.New("not flushed")
	f.u.Check(context.Background(), false)
	f.u.Advance(context.Background())
	f.wantState(api.UpdateFailed, api.UpdateReasonInternal)
	if slices.Contains(f.tasks.created, TaskInstall) || len(f.tasks.live()) != 0 {
		t.Fatalf("created %q, left %q: the install must not start without a guard on the disk", f.tasks.created, f.tasks.live())
	}
}

// The guard ends with the confirmation and with rolled_back, so what was installed is on the disk before either is
// written; a flush that fails is no reason to leave the update open.
func TestTheInstallIsOnTheDiskBeforeTheGuardEnds(t *testing.T) {
	for _, flushErr := range []error{nil, errors.New("not flushed")} {
		f := newFixture(t)
		f.toInstalling()
		f.setPhase(PhaseInstalled, nil)
		f.restart(testTarget)
		f.u.Startup(context.Background())
		var at Phase
		f.tasks.persistErr, f.tasks.onPersistInstall = flushErr, func() { at = f.record().Phase }
		f.u.CheckedIn(f.u.Status())
		f.wantState(api.UpdateUpdated, "")
		if at != PhaseInstalled {
			t.Fatalf("flush error %v: flushed in phase %q, want before the confirmation is written", flushErr, at)
		}

		f = newFixture(t)
		f.toInstalling()
		h := f.setPhase(PhaseInstalled, nil)
		f.clock.Add(ConfirmWindow + time.Minute)
		o := InstallOptions{Paths: f.paths, Runner: &fakeRunner{}, Tasks: f.tasks, Service: &fakeService{}, Clock: f.clock.Now, Event: f.ev.add, Sleep: sleepClock(f)}
		at = ""
		f.tasks.persistErr, f.tasks.onPersistInstall = flushErr, func() { at = f.record().Phase }
		if out, err := RunGuard(context.Background(), o, h.ID); out != GuardRolledBack || err != nil {
			t.Fatalf("guard: %v %v", out, err)
		}
		if at != PhaseRollingBack {
			t.Fatalf("flush error %v: flushed in phase %q, want before rolled_back is written", flushErr, at)
		}
	}
}

// A flush of the system drive is expensive: once per hand-off, however many check-ins it stays open.
func TestTheInstallIsFlushedOncePerHandoff(t *testing.T) {
	count := func(f *fixture) (n int) {
		for _, s := range f.tasks.steps {
			if s == "persist install" {
				n++
			}
		}
		return n
	}
	f := newFixture(t)
	f.toInstalling()
	f.setPhase(PhaseRollingBack, func(h *Handoff) { h.GuardAttempts, h.Reason = 1, api.UpdateReasonNotConfirmed })
	f.restart(testTarget)
	f.u.Startup(context.Background())
	for range 10 {
		f.u.CheckedIn(f.u.Status())
		f.clock.Add(time.Minute)
	}
	if n := count(f); n != 1 {
		t.Fatalf("%d flushes in 10 check-ins beside a guard at work, want 1", n)
	}
	// An install that failed: Windows Installer put the old version back, and the old agent ends the hand-off.
	f = newFixture(t)
	f.toInstalling()
	f.installFailed(1603)
	var live int
	var open bool
	f.tasks.onPersistInstall = func() {
		live = len(f.tasks.defs)
		_, open, _ = f.u.o.Paths.readHandoff()
	}
	f.u.PollInstall(context.Background())
	f.wantState(api.UpdateFailed, api.UpdateReasonInstallFailed)
	if n := count(f); n != 1 || live != 2 || !open {
		t.Fatalf("%d flushes with %d tasks registered, record there: %v; want 1 with both and the record", n, live, open)
	}

	// Another phase or hand-off is flushed again; one that fails is tried three times.
	f = newFixture(t)
	for _, k := range []struct {
		id    string
		phase Phase
		err   error
		want  int
	}{{"a", PhaseInstalling, nil, 1}, {"a", PhaseInstalled, nil, 2}, {"b", PhaseInstalled, nil, 3}, {"c", PhaseInstalled, errors.New("disk"), 6}} {
		f.tasks.persistErr = k.err
		for range 5 {
			f.u.flushInstall(k.id, k.phase)
		}
		if n := count(f); n != k.want {
			t.Fatalf("%s %s: %d flushes so far, want %d", k.id, k.phase, n, k.want)
		}
	}
}

// Two loops check in (heartbeat and command): the second must not end the
// hand-off while the first is still flushing the install.
func TestASecondCheckInWaitsForTheFlush(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	f.setPhase(PhaseInstalled, nil)
	f.restart(testTarget)
	f.u.Startup(context.Background())
	done := make(chan struct{})
	var once sync.Once
	var during Phase
	f.tasks.onPersistInstall = func() {
		once.Do(func() {
			go func() { defer close(done); f.u.CheckedIn(f.u.Status()) }()
			select {
			case <-done:
			case <-time.After(500 * time.Millisecond):
			}
			if r, ok, err := f.u.o.Paths.readHandoff(); err == nil && ok {
				during = r.Phase
			}
		})
	}
	f.u.CheckedIn(f.u.Status())
	<-done
	if during != PhaseInstalled {
		t.Fatalf("the hand-off was %q while the flush was still running, want %q", during, PhaseInstalled)
	}
	f.wantState(api.UpdateUpdated, "")
}

func TestNothingNewerClearsAReportedFinishedState(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.console.set(func(c *fakeConsole) { c.resp = nil })
	f.u.Check(ctx, false)
	if f.status() != nil {
		t.Fatal("204 with no state made a status")
	}
	f.u.mu.Lock()
	f.u.setLocked(testTarget, api.UpdateRolledBack, api.UpdateReasonNotConfirmed, 1, nil)
	f.u.mu.Unlock()
	f.u.Check(ctx, false)
	f.wantState(api.UpdateRolledBack, api.UpdateReasonNotConfirmed) // not reported yet: kept
	f.u.CheckedIn(f.u.Status())
	f.u.Check(ctx, false)
	if f.status() != nil {
		t.Fatal("a reported rolled_back state stays after 204")
	}
	// An attempt that had not finished is dropped at once (withdrawn).
	f.u.mu.Lock()
	f.u.setLocked(testTarget, api.UpdateWaiting, api.UpdateReasonWindow, 1, nil)
	f.u.mu.Unlock()
	f.u.Check(ctx, false)
	if f.status() != nil {
		t.Fatal("a withdrawn release's waiting state stays")
	}
}

func TestEveryFailureReasonIsReportedAndValid(t *testing.T) {
	other := func(f *fixture) {
		k := newKey(t)
		f.console.offer(t, k, manifestFor(testTarget, f.msi), f.msi)
	}
	tamper := func(f *fixture) {
		raw, _ := manifestFor(testTarget, f.msi).Marshal()
		sig, _ := release.Sign(f.key.priv, raw)
		bad := append([]byte(nil), raw...)
		bad[len(bad)-3] = ' '
		f.console.set(func(c *fakeConsole) {
			c.resp = &api.ReleaseResponse{Version: testTarget, Manifest: bad, Signature: sig}
		})
	}
	invalid := func(f *fixture) {
		f.console.offerRaw(t, f.key, testTarget, []byte(`{"format":1}`+"\n"), f.msi)
	}
	version := func(v string) func(*fixture) {
		return func(f *fixture) { f.console.offer(t, f.key, manifestFor(v, f.msi), f.msi) }
	}
	cases := []struct {
		name   string
		setup  func(f *fixture)
		reason api.UpdateReason
		target string
	}{
		{"unknown_key", other, api.UpdateReasonUnknownKey, testTarget},
		{"signature_invalid", tamper, api.UpdateReasonSignatureInvalid, testTarget},
		{"manifest_invalid", invalid, api.UpdateReasonManifestInvalid, testTarget},
		{"downgrade_refused: same version", version(testRunning), api.UpdateReasonDowngradeRefused, testRunning},
		{"downgrade_refused: older", version("0.4.1"), api.UpdateReasonDowngradeRefused, "0.4.1"},
		{"unsupported_os", func(f *fixture) { f.osBuild = 14393 }, api.UpdateReasonUnsupportedOS, testTarget},
		{"unsupported_os: build unknown", func(f *fixture) { f.osBuild = 0 }, api.UpdateReasonUnsupportedOS, testTarget},
		{"size_mismatch: longer", func(f *fixture) { f.console.set(func(c *fakeConsole) { c.extra = []byte("more") }) }, api.UpdateReasonSizeMismatch, testTarget},
		{"size_mismatch: shorter", func(f *fixture) {
			f.console.set(func(c *fakeConsole) { c.artifact = c.artifact[:len(c.artifact)-10] })
		}, api.UpdateReasonSizeMismatch, testTarget},
		{"hash_mismatch", func(f *fixture) {
			f.console.set(func(c *fakeConsole) { c.artifact = msiBytes(t, testTarget, len(c.artifact)) })
		}, api.UpdateReasonHashMismatch, testTarget},
		{"download_failed", func(f *fixture) { f.console.set(func(c *fakeConsole) { c.artStatus = 500 }) }, api.UpdateReasonDownloadFailed, testTarget},
		{"authenticode_invalid", func(f *fixture) { f.auth.set(testMSIName, ErrAuthenticodeInvalid) }, api.UpdateReasonAuthenticodeInvalid, testTarget},
		{"authenticode incomplete fails closed", func(f *fixture) { f.auth.set(testMSIName, ErrAuthenticodeIncomplete) }, api.UpdateReasonAuthenticodeInvalid, testTarget},
		{"publisher_mismatch", func(f *fixture) { f.auth.set(testMSIName, ErrPublisherMismatch) }, api.UpdateReasonPublisherMismatch, testTarget},
		{"disk_full", func(f *fixture) {
			f.opts.writeHook = func(w io.Writer) io.Writer { return fullDisk{} }
			f.u = New(f.opts)
		}, api.UpdateReasonDiskFull, testTarget},
		{"internal: no rollback copy", func(f *fixture) { _ = emptyDir(f.paths.CurrentDir()) }, api.UpdateReasonInternal, testTarget},
		{"internal: task creation", func(f *fixture) { f.tasks.failOn = TaskInstall }, api.UpdateReasonInternal, testTarget},
		{"internal: guard task not on the disk", func(f *fixture) { f.tasks.persistErr = errors.New("not flushed") }, api.UpdateReasonInternal, testTarget},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			c.setup(f)
			ctx := context.Background()
			f.u.Check(ctx, false)
			f.u.Advance(ctx)
			s := f.wantState(api.UpdateFailed, c.reason)
			if s.TargetVersion != c.target || s.Attempt != 1 || s.InstallExitCode != nil {
				t.Fatalf("status %+v", *s)
			}
			if f.ev.count(EventFailed) != 1 {
				t.Fatalf("events %v, want one %d", f.ev.ids(), EventFailed)
			}
			if f.host.isHeld() {
				t.Fatal("the hold stays after a failure")
			}
			if live := f.tasks.live(); len(live) != 0 {
				t.Fatalf("tasks left: %v", live)
			}
			if fileExists(f.paths.Handoff()) {
				t.Fatal("pending.json left after a failure")
			}
			// No tight loop: the next normal check inside the backoff does
			// nothing, one after it is attempt 2.
			gets := len(f.console.releaseQ)
			f.u.Check(ctx, false)
			f.u.Advance(ctx)
			if s2 := f.status(); s2.Attempt != 1 || s2.State != api.UpdateFailed {
				t.Fatalf("a check inside the backoff changed the status: %+v", *s2)
			}
			if len(f.console.releaseQ) != gets+1 {
				t.Fatal("the check did not ask the console")
			}
			f.clock.Add(61 * time.Minute)
			f.u.Check(ctx, false)
			want := 2
			if c.reason == api.UpdateReasonUnknownKey || c.reason == api.UpdateReasonSignatureInvalid || c.reason == api.UpdateReasonManifestInvalid {
				// Unverified: logged again after its own backoff, but what
				// the console says unsigned never counts attempts.
				want = 1
				if f.ev.count(EventFailed) != 2 {
					t.Fatalf("events %v: the unverified answer is not reported again after its backoff", f.ev.ids())
				}
			}
			if s3 := f.status(); s3.Attempt != want {
				t.Fatalf("after the backoff: %+v, want attempt %d", *s3, want)
			}
		})
	}
}

type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) {
	return 0, &os.PathError{Op: "write", Path: "x", Err: diskFullError}
}

func TestBackoffDoublesAndIsCapped(t *testing.T) {
	f := newFixture(t)
	f.u.mu.Lock()
	defer f.u.mu.Unlock()
	for _, c := range []struct {
		attempt int
		want    time.Duration
	}{{1, time.Hour}, {2, 2 * time.Hour}, {3, 4 * time.Hour}, {5, 16 * time.Hour}, {6, 24 * time.Hour}, {40, 24 * time.Hour}} {
		f.u.failLocked(testTarget, api.UpdateReasonDownloadFailed, c.attempt, nil)
		if got := f.u.st.NextAttempt.Sub(t0); got != c.want {
			t.Errorf("attempt %d: backoff %v, want %v", c.attempt, got, c.want)
		}
	}
}

// A download cut in the middle resumes with Range from where it stopped.
func TestResumeAfterACutDownload(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.console.set(func(c *fakeConsole) { c.cutAfter = 100_000 })
	f.u.Check(ctx, false)
	f.u.Advance(ctx)
	f.wantState(api.UpdateFailed, api.UpdateReasonDownloadFailed)
	st, err := os.Stat(f.paths.Part(testMSIName))
	if err != nil || st.Size() != 100_000 {
		t.Fatalf("the .part file after the cut: %v, %v", st, err)
	}
	f.clock.Add(61 * time.Minute)
	f.u.Check(ctx, false)
	f.u.Advance(ctx)
	f.wantState(api.UpdateInstalling, "")
	if s := f.status(); s.Attempt != 2 {
		t.Fatalf("attempt %d, want 2", s.Attempt)
	}
	if r := f.console.ranges; len(r) != 2 || r[0] != "" || r[1] != "bytes=100000-" {
		t.Fatalf("Range headers %q", r)
	}
	if b, _ := os.ReadFile(f.paths.Staged(testMSIName)); sha(b) != sha(f.msi) {
		t.Fatal("the resumed file is not the MSI")
	}
}

// A console that ignores Range sends the whole file; the agent starts over.
func TestRangeIgnoredStartsTheFileAgain(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := os.WriteFile(f.paths.Part(testMSIName), []byte("stale partial bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.console.set(func(c *fakeConsole) { c.ignoreRng = true })
	f.toInstalling()
	if b, _ := os.ReadFile(f.paths.Staged(testMSIName)); sha(b) != sha(f.msi) {
		t.Fatal("the staged file is not the MSI")
	}
	_ = ctx
}

// An already staged file is not downloaded again (a restart while waiting).
func TestStagedFileIsKeptAcrossARestart(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.host.window = false
	f.u.Check(ctx, false)
	f.u.Advance(ctx)
	f.wantState(api.UpdateWaiting, api.UpdateReasonWindow)
	f.restart(testRunning)
	f.host.window = true
	f.u.Check(ctx, false)
	f.u.Advance(ctx)
	f.wantState(api.UpdateInstalling, "")
	if f.console.artifactGs != 1 {
		t.Fatalf("%d artifact downloads, want 1", f.console.artifactGs)
	}
}

func TestWaitingRules(t *testing.T) {
	ctx := context.Background()
	t.Run("busy before the download", func(t *testing.T) {
		f := newFixture(t)
		f.host.busy = true
		f.u.Check(ctx, false)
		f.u.Advance(ctx)
		f.wantState(api.UpdateWaiting, api.UpdateReasonBusy)
		if f.console.artifactGs != 0 {
			t.Fatal("downloaded while a run was active")
		}
		f.host.busy = false
		f.u.Advance(ctx)
		f.wantState(api.UpdateInstalling, "")
	})
	t.Run("before_backup", func(t *testing.T) {
		f := newFixture(t)
		f.host.due = true
		f.u.Check(ctx, false)
		f.u.Advance(ctx)
		f.wantState(api.UpdateWaiting, api.UpdateReasonBeforeBackup)
		f.u.Advance(ctx)
		if f.ev.count(EventWaiting) != 1 {
			t.Fatalf("waiting events %v: one per reason", f.ev.ids())
		}
		f.host.due = false
		f.u.Advance(ctx)
		f.wantState(api.UpdateInstalling, "")
	})
	t.Run("window", func(t *testing.T) {
		f := newFixture(t)
		f.host.window = false
		f.u.Check(ctx, false)
		f.u.Advance(ctx)
		s := f.wantState(api.UpdateWaiting, api.UpdateReasonWindow)
		f.clock.Add(time.Minute)
		f.u.Advance(ctx)
		if s2 := f.wantState(api.UpdateWaiting, api.UpdateReasonWindow); !s2.Since.Equal(s.Since) {
			t.Fatal("since moved while the reason stayed")
		}
		if fileExists(f.paths.Handoff()) || f.host.isHeld() {
			t.Fatal("handed off outside the window")
		}
	})
	t.Run("forced ignores the window, not the other rules", func(t *testing.T) {
		f := newFixture(t)
		f.host.window = false
		f.host.due = true
		if err := f.u.RequestCheck(testTarget); err != nil {
			t.Fatal(err)
		}
		f.u.Check(ctx, true)
		f.u.Advance(ctx)
		f.wantState(api.UpdateWaiting, api.UpdateReasonBeforeBackup)
		f.host.due = false
		f.host.busy = true
		f.u.Advance(ctx)
		f.wantState(api.UpdateWaiting, api.UpdateReasonBusy)
		f.host.busy = false
		// A restart keeps the forced attempt (state.json).
		f.restart(testRunning)
		f.u.Check(ctx, false)
		f.u.Advance(ctx)
		f.wantState(api.UpdateInstalling, "")
	})
	t.Run("a run that starts between the rules and the hold", func(t *testing.T) {
		f := newFixture(t)
		f.u.Check(ctx, false)
		f.host.busy = false
		h := &raceHost{fakeHost: f.host}
		f.opts.Host = h
		f.u.o.Host = h
		f.u.Advance(ctx)
		f.wantState(api.UpdateWaiting, api.UpdateReasonBusy)
		if fileExists(f.paths.Handoff()) {
			t.Fatal("handed off without the hold")
		}
	})
}

// raceHost refuses the hold as if a run had just started.
type raceHost struct{ *fakeHost }

func (raceHost) Hold() bool { return false }

func TestRollbackCopyRule(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		setup func(f *fixture)
		ok    bool
	}{
		{"none", func(f *fixture) { _ = emptyDir(f.paths.CurrentDir()) }, false},
		{"another version only", func(f *fixture) { _ = emptyDir(f.paths.CurrentDir()); f.putRollbackCopy("0.4.1") }, false},
		{"not an MSI", func(f *fixture) {
			_ = emptyDir(f.paths.CurrentDir())
			_ = os.WriteFile(filepath.Join(f.paths.CurrentDir(), "x.msi"), []byte("junk"), 0o600)
		}, false},
		{"fails Authenticode", func(f *fixture) { f.auth.set("cryobackup-agent-0.4.2.msi", ErrAuthenticodeInvalid) }, false},
		{"another publisher", func(f *fixture) { f.auth.set("cryobackup-agent-0.4.2.msi", ErrPublisherMismatch) }, false},
		{"the running version, verified", func(f *fixture) {}, true},
		{"the running version with a fourth field", func(f *fixture) {
			_ = emptyDir(f.paths.CurrentDir())
			_ = os.WriteFile(filepath.Join(f.paths.CurrentDir(), "agent.MSI"), msiBytes(t, "0.4.2.17", 1000), 0o600)
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			c.setup(f)
			f.u.Check(ctx, false)
			f.u.Advance(ctx)
			if c.ok {
				f.wantState(api.UpdateInstalling, "")
				return
			}
			f.wantState(api.UpdateFailed, api.UpdateReasonInternal)
			if f.ev.count(EventNoRollback) != 1 || !strings.Contains(f.log.String(), "no verified rollback copy") {
				t.Fatalf("events %v / log %s: the missing rollback copy is not named", f.ev.ids(), f.log)
			}
			if fileExists(f.paths.Handoff()) || len(f.tasks.created) != 0 || fileExists(f.paths.GuardExe()) {
				t.Fatal("the update started without a rollback copy")
			}
			if !fileExists(f.paths.Staged(testMSIName)) {
				t.Fatal("the verified download was thrown away")
			}
		})
	}
}

func TestUnprotectedStateRefusesTheHandoff(t *testing.T) {
	f := newFixture(t)
	f.opts.Protected = func() bool { return false }
	f.u = New(f.opts)
	f.u.Check(context.Background(), false)
	f.u.Advance(context.Background())
	f.wantState(api.UpdateFailed, api.UpdateReasonInternal)
	if len(f.tasks.created) != 0 {
		t.Fatal("tasks created from an unverified state directory")
	}
}

// msiexec failed while the old service still runs: install_failed with the
// exit code, both tasks and the staged files go, runs start again.
func TestInstallFailedWhileTheOldServiceRuns(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.toInstalling()
	f.u.PollInstall(ctx)
	f.wantState(api.UpdateInstalling, "") // no result yet
	f.installFailed(1603)
	f.u.PollInstall(ctx)
	s := f.wantState(api.UpdateFailed, api.UpdateReasonInstallFailed)
	if s.InstallExitCode == nil || *s.InstallExitCode != 1603 {
		t.Fatalf("install_exit_code %v", s.InstallExitCode)
	}
	if len(f.tasks.live()) != 0 || f.host.isHeld() || fileExists(f.paths.Handoff()) {
		t.Fatalf("not cleaned up: tasks %v held %v", f.tasks.live(), f.host.isHeld())
	}
	if n := dirNames(t, f.paths.StagingDir()); len(n) != 0 {
		t.Fatalf("staging %v", n)
	}
	if n := dirNames(t, f.paths.GuardDir()); len(n) != 0 {
		t.Fatalf("guard %v", n)
	}
	if !strings.Contains(strings.Join(f.ev.lines, "\n"), "msiexec exit 1603") {
		t.Fatalf("events %v", f.ev.lines)
	}
}

// The old agent started again during its hand-off (Windows Installer's
// rollback restarted it before the install task wrote its result).
func TestOldAgentRestartedDuringItsHandoff(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.toInstalling()
	f.host.Release()
	f.restart(testRunning)
	f.u.Startup(ctx)
	f.wantState(api.UpdateInstalling, "")
	if !f.host.isHeld() {
		t.Fatal("no hold after the restart")
	}
	f.u.Check(ctx, false) // nothing new is looked for during a hand-off
	if len(f.console.releaseQ) != 1 {
		t.Fatal("checked during the hand-off")
	}
	f.installFailed(1603)
	f.u.PollInstall(ctx)
	f.wantState(api.UpdateFailed, api.UpdateReasonInstallFailed)
	if f.host.isHeld() {
		t.Fatal("the hold stays")
	}
}

// Still the old version long after the deadline, with no result and no
// rollback: the hold is not kept for ever.
func TestHandoffGivenUpPastTheDeadline(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.toInstalling()
	f.setPhase(PhaseInstalled, nil)
	f.clock.Add(40 * time.Minute)
	f.u.PollInstall(ctx)
	f.wantState(api.UpdateInstalling, "")
	f.clock.Add(10 * time.Minute)
	f.u.PollInstall(ctx)
	f.wantState(api.UpdateFailed, api.UpdateReasonInternal)
	if f.host.isHeld() || len(f.tasks.live()) != 0 {
		t.Fatal("not released")
	}
}

// The hand-off was made while the clock was days ahead, and the clock has been set right since: the
// hold ends after the same window, counted from when the agent saw it, and a restart in between
// (the record is on disk) only starts that window again.
func TestHandoffFromAClockAheadIsGivenUp(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.toInstalling()
	f.setPhase(PhaseInstalled, nil)
	f.clock.Add(-400 * 24 * time.Hour)
	f.u.PollInstall(ctx)
	f.clock.Add(20 * time.Minute)
	f.restart(testRunning)
	f.u.Startup(ctx)
	f.clock.Add(40 * time.Minute)
	f.u.PollInstall(ctx)
	f.wantState(api.UpdateInstalling, "") // an install that runs keeps its time
	f.clock.Add(10 * time.Minute)
	f.u.PollInstall(ctx)
	f.wantState(api.UpdateFailed, api.UpdateReasonInternal)
	if f.host.isHeld() || len(f.tasks.live()) != 0 {
		t.Fatal("not released")
	}
}

// The new agent confirms itself after its first accepted check-in.
func TestNewVersionConfirmsAfterItsFirstCheckIn(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.toInstalling()
	oldCopy := f.record().RollbackMSI
	f.setPhase(PhaseInstalled, nil)
	// Windows Installer replaced the agent: the new version starts.
	f.restart(testTarget)
	f.u.Startup(ctx)
	f.wantState(api.UpdateInstalling, "")
	if f.record().Phase != PhaseInstalled {
		t.Fatal("confirmed before a check-in")
	}
	f.u.CheckedIn(f.u.Status())
	s := f.wantState(api.UpdateUpdated, "")
	if s.TargetVersion != testTarget || s.Attempt != 1 {
		t.Fatalf("status %+v", *s)
	}
	if len(f.tasks.live()) != 0 {
		t.Fatalf("tasks left %v", f.tasks.live())
	}
	cur := dirNames(t, f.paths.CurrentDir())
	if !slices.Equal(cur, []string{testMSIName}) {
		t.Fatalf("update\\current = %v, want only the new MSI", cur)
	}
	if fileExists(oldCopy) {
		t.Fatal("the old rollback copy is left")
	}
	for _, d := range []string{f.paths.StagingDir(), f.paths.GuardDir()} {
		if n := dirNames(t, d); len(n) != 0 {
			t.Fatalf("%s: %v", d, n)
		}
	}
	if fileExists(f.paths.Handoff()) {
		t.Fatal("the hand-off record is left")
	}
	if f.ev.count(EventUpdated) != 1 {
		t.Fatalf("events %v", f.ev.ids())
	}
	// Reported, then a check that finds nothing newer clears it.
	f.u.CheckedIn(f.u.Status())
	f.console.set(func(c *fakeConsole) { c.resp = nil })
	f.u.Check(ctx, false)
	if f.status() != nil {
		t.Fatal("updated stays after 204")
	}
}

// A guard that is rolling back wins over a late confirmation.
func TestConfirmationYieldsToAGuardThatIsRollingBack(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.toInstalling()
	f.restart(testTarget)
	f.u.Startup(ctx)
	f.setPhase(PhaseRollingBack, func(h *Handoff) { h.GuardAttempts = 1 })
	f.u.CheckedIn(f.u.Status())
	f.wantState(api.UpdateInstalling, "")
	if f.record().Phase != PhaseRollingBack {
		t.Fatal("confirmed during a rollback")
	}
	// The rollback gives up (the new version was never removed): it confirms.
	f.setPhase(PhaseGuardFailed, func(h *Handoff) { h.GuardStep, h.GuardExitCode = "uninstall", 1603 })
	f.u.CheckedIn(f.u.Status())
	f.wantState(api.UpdateUpdated, "")
	if f.ev.count(EventGuardFailed) != 1 {
		t.Fatalf("the failed rollback is not reported: %v", f.ev.ids())
	}
	if n := dirNames(t, f.paths.CurrentDir()); !slices.Equal(n, []string{testMSIName}) {
		t.Fatalf("update\\current %v: the confirmed version's MSI must be the rollback copy", n)
	}
}

// The restored agent reports rolled_back and never installs that version
// again from a normal check; update_agent naming it clears the record.
func TestRolledBackVersionIsNotRetriedUntilTheOperatorAsks(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.toInstalling()
	exit := 1603
	f.setPhase(PhaseRolledBack, func(h *Handoff) { h.Reason, h.InstallExitCode = api.UpdateReasonInstallFailed, &exit })
	f.host.Release()
	f.restart(testRunning)
	f.u.Startup(ctx)
	s := f.wantState(api.UpdateRolledBack, api.UpdateReasonInstallFailed)
	if s.InstallExitCode == nil || *s.InstallExitCode != 1603 {
		t.Fatalf("status %+v", *s)
	}
	if f.ev.count(EventRolledBack) != 1 || fileExists(f.paths.Handoff()) || f.host.isHeld() {
		t.Fatal("the rolled_back record is not taken over and cleared")
	}
	for i := 0; i < 3; i++ {
		f.clock.Add(25 * time.Hour)
		f.u.Check(ctx, false)
		f.u.Advance(ctx)
		f.u.NotifyTarget(testTarget)
	}
	f.wantState(api.UpdateRolledBack, api.UpdateReasonInstallFailed)
	if f.console.artifactGs != 1 {
		t.Fatalf("the rolled-back version was downloaded again (%d downloads)", f.console.artifactGs)
	}
	// A restart keeps the record.
	f.restart(testRunning)
	f.u.Check(ctx, false)
	f.wantState(api.UpdateRolledBack, api.UpdateReasonInstallFailed)
	// update_agent for another version does not clear it.
	_ = f.u.RequestCheck("0.6.0")
	f.u.Check(ctx, true)
	f.wantState(api.UpdateRolledBack, api.UpdateReasonInstallFailed)
	// The operator's Retry names it.
	if err := f.u.RequestCheck(testTarget); err != nil {
		t.Fatal(err)
	}
	f.u.Check(ctx, true)
	s = f.wantState(api.UpdatePending, "")
	if s.Attempt != 2 {
		t.Fatalf("attempt %d, want 2", s.Attempt)
	}
	f.u.Advance(ctx)
	f.wantState(api.UpdateInstalling, "")
}

func TestSelfUpdateOff(t *testing.T) {
	f := newFixture(t)
	f.opts.Mode = Mode{Level: "info", Message: "off"}
	f.u = New(f.opts)
	if err := f.u.RequestCheck(testTarget); !errors.Is(err, ErrOff) {
		t.Fatalf("RequestCheck = %v, want ErrOff", err)
	}
	f.u.Check(context.Background(), true)
	f.u.NotifyTarget(testTarget)
	if len(f.console.releaseQ) != 0 || f.status() != nil {
		t.Fatal("an agent with self-update off asked for a release")
	}
	// It still confirms a hand-off made by an earlier build (a new build
	// that is misbuilt must not be rolled back for that).
	_ = writeJSON(f.paths.Handoff(), Handoff{ID: "00000000000000aa", Phase: PhaseInstalled, From: testRunning, To: "0.5.0",
		MSI: f.paths.Staged(testMSIName), Attempt: 1})
	f.opts.Trust.Version = testTarget
	f.u = New(f.opts)
	f.u.Startup(context.Background())
	f.u.CheckedIn(f.u.Status())
	f.wantState(api.UpdateUpdated, "")
	var nilU *Updater
	if nilU.Status() != nil || nilU.RequestCheck("1.0.0") == nil || nilU.On() {
		t.Fatal("a nil updater is not off")
	}
	nilU.CheckedIn(nil)
	nilU.NotifyTarget("1.0.0")
	nilU.Startup(context.Background())
	nilU.Run(context.Background())
}

func TestPassiveUpdaterChangesNothing(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	before, _ := os.ReadFile(f.paths.State())
	f.opts.Passive = true
	f.opts.Trust.Version = testTarget
	f.u = New(f.opts)
	f.u.Startup(context.Background())
	f.u.CheckedIn(f.u.Status())
	f.u.Check(context.Background(), true)
	f.wantState(api.UpdateInstalling, "")
	after, _ := os.ReadFile(f.paths.State())
	if string(before) != string(after) || f.record().Phase != PhaseInstalling {
		t.Fatal("a one-shot process changed the update state")
	}
}

func TestReleaseTargetFromThePolicyKicksACheck(t *testing.T) {
	f := newFixture(t)
	f.u.NotifyTarget("0.4.1") // older: nothing
	f.u.NotifyTarget("junk")
	select {
	case <-f.u.kick:
		t.Fatal("kicked for an older or invalid target")
	default:
	}
	f.u.NotifyTarget(testTarget)
	select {
	case <-f.u.kick:
	default:
		t.Fatal("no check for a newer target")
	}
}

// Run, end to end with the real loop: the first check waits for the first
// accepted check-in, then the hand-off happens without any other prompt.
func TestRunLoopHandsOffAfterTheFirstCheckIn(t *testing.T) {
	f := newFixture(t)
	f.opts.Clock = time.Now
	f.opts.AdvanceEvery = 20 * time.Millisecond
	f.opts.InstallPoll = 20 * time.Millisecond
	f.u = New(f.opts)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.u.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	if len(f.console.releaseQ) != 0 {
		t.Fatal("checked before the first check-in")
	}
	f.u.CheckedIn(nil)
	deadline := time.Now().Add(20 * time.Second)
	for !fileExists(f.paths.Handoff()) {
		if time.Now().After(deadline) {
			t.Fatalf("no hand-off within 20 s; log:\n%s", f.log)
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.installFailed(1618)
	for {
		if s := f.u.Status(); s != nil && s.State == api.UpdateFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("install result not seen; log:\n%s", f.log)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
}
