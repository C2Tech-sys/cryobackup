package updater

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// Fix round of the delta verification (attempt 3): a confirmed hand-off
// whose staged MSI is gone or changed gets its rollback copy back, says so
// loudly while it cannot, and blocks nothing once it has.

// stagedGone is a confirmable hand-off whose staged MSI was removed after
// the install (an antivirus quarantine, a clean-up), confirmed by the new
// version's first check-in.
func stagedGone(t *testing.T) *fixture {
	t.Helper()
	f := confirmable(t)
	if err := os.Remove(f.paths.Staged(testMSIName)); err != nil {
		t.Fatal(err)
	}
	f.u.CheckedIn(f.u.Status())
	if h := f.record(); h.Phase != PhaseConfirmed {
		t.Fatalf("phase %s, want confirmed kept", h.Phase)
	}
	return f
}

// wantCurrentIs checks update\current holds exactly one file, with content.
func wantCurrentIs(t *testing.T, f *fixture, content []byte) {
	t.Helper()
	n := dirNames(t, f.paths.CurrentDir())
	if len(n) != 1 {
		t.Fatalf("update\\current = %v, want one rollback copy", n)
	}
	if sum, _, err := fileSHA256(filepath.Join(f.paths.CurrentDir(), n[0])); err != nil || sum != sha(content) {
		t.Fatalf("update\\current\\%s is not the expected MSI: %v", n[0], err)
	}
}

// The verifier's repro: the copy is downloaded again, placed, the record
// cleared, updated reported, and the newer release is handed off.
func TestAStagedMSIThatIsGoneIsDownloadedAgainAndANewerReleaseHandedOff(t *testing.T) {
	f := stagedGone(t)
	first := f.msi
	next := msiBytes(t, "0.6.0", 2000)
	f.console.offer(t, f.key, manifestFor("0.6.0", next), next)
	ctx := context.Background()
	for range 3 {
		f.u.Check(ctx, false)
		f.u.Advance(ctx)
	}
	wantCurrentIs(t, f, first)
	h := f.record()
	if h.To != "0.6.0" || h.Phase != PhaseInstalling {
		t.Fatalf("record %s -> %s %s, want the 0.6.0 hand-off", h.From, h.To, h.Phase)
	}
	if s := f.wantState(api.UpdateInstalling, ""); s.TargetVersion != "0.6.0" {
		t.Fatalf("status %+v", *s)
	}
	f.u.mu.Lock()
	pending := f.u.st.CopyPending
	f.u.mu.Unlock()
	if pending != "" {
		t.Fatalf("copy still pending: %q", pending)
	}
}

// A console that refuses the artifact (withdrawn): failed/download_failed is
// in the heartbeat, retried hourly, the alarm at most hourly across
// restarts; a matching file that appears in update\current ends it.
func TestAMissingRollbackCopyIsLoudUntilAMatchingFileAppears(t *testing.T) {
	f := stagedGone(t)
	f.console.set(func(c *fakeConsole) { c.artStatus = http.StatusNotFound; c.resp = nil })
	ctx := context.Background()
	f.u.Check(ctx, false)
	s := f.wantState(api.UpdateFailed, api.UpdateReasonDownloadFailed)
	if s.TargetVersion != testTarget {
		t.Fatalf("status target %s, want the running version %s", s.TargetVersion, testTarget)
	}
	if f.ev.count(EventNoRollback) != 1 {
		t.Fatalf("events %v", f.ev.ids())
	}
	gets := func() int {
		f.console.mu.Lock()
		defer f.console.mu.Unlock()
		return f.console.artifactGs
	}
	g := gets()
	// Within the hour: no new download, no new alarm, also after a restart.
	f.clock.Add(10 * time.Minute)
	f.u.Check(ctx, false)
	f.restart(testTarget)
	f.u.Startup(ctx)
	f.u.CheckedIn(f.u.Status())
	f.u.Check(ctx, false)
	if gets() != g || f.ev.count(EventNoRollback) != 1 {
		t.Fatalf("retried within the hour: downloads %d -> %d, events %v", g, gets(), f.ev.ids())
	}
	f.wantState(api.UpdateFailed, api.UpdateReasonDownloadFailed)
	// An hour on: tried again, alarmed again.
	f.clock.Add(time.Hour)
	f.u.Check(ctx, false)
	if gets() == g || f.ev.count(EventNoRollback) != 2 {
		t.Fatalf("not retried after the hour: downloads %d -> %d, events %v", g, gets(), f.ev.ids())
	}
	// The RMM installer leaves the same MSI in update\current.
	rmm := filepath.Join(f.paths.CurrentDir(), "from-the-rmm.msi")
	if err := os.WriteFile(rmm, f.msi, 0o600); err != nil {
		t.Fatal(err)
	}
	f.u.CheckedIn(f.u.Status())
	if fileExists(f.paths.Handoff()) {
		t.Fatal("the record stays with a matching copy in update\\current")
	}
	if n := dirNames(t, f.paths.CurrentDir()); !slices.Equal(n, []string{"from-the-rmm.msi"}) {
		t.Fatalf("update\\current = %v", n)
	}
	f.wantState(api.UpdateUpdated, "")
}

// A download that does not match the record's size and SHA-256 is not
// placed.
func TestATamperedRollbackCopyDownloadIsNotPlaced(t *testing.T) {
	f := stagedGone(t)
	old := dirNames(t, f.paths.CurrentDir())
	oldSum, _, _ := fileSHA256(filepath.Join(f.paths.CurrentDir(), old[0]))
	tampered := msiBytes(t, testTarget, len(f.msi)) // same size, other bytes
	f.console.set(func(c *fakeConsole) { c.byName[testMSIName] = tampered; c.curName = ""; c.resp = nil })
	f.u.Check(context.Background(), false)
	f.wantState(api.UpdateFailed, api.UpdateReasonDownloadFailed)
	if n := dirNames(t, f.paths.CurrentDir()); !slices.Equal(n, old) {
		t.Fatalf("update\\current %v -> %v", old, n)
	}
	if sum, _, _ := fileSHA256(filepath.Join(f.paths.CurrentDir(), old[0])); sum != oldSum {
		t.Fatal("the old rollback copy changed")
	}
	if f.record().Phase != PhaseConfirmed {
		t.Fatal("the record moved")
	}
	for _, n := range dirNames(t, f.paths.StagingDir()) {
		if sum, _, _ := fileSHA256(filepath.Join(f.paths.StagingDir(), n)); sum == sha(tampered) {
			t.Fatalf("the tampered download stays in staging as %s", n)
		}
	}
}

// Attempt 4. A busy agent defers the download, never the status: failed
// from the first attempt on for as long as runs go on, updated once the copy
// is placed when idle.
func TestAMissingRollbackCopyIsFailedWhileBusyAndPlacedOnceIdle(t *testing.T) {
	f := stagedGone(t)
	f.console.set(func(c *fakeConsole) { c.resp = nil })
	f.host.mu.Lock()
	f.host.busy = true
	f.host.mu.Unlock()
	ctx := context.Background()
	gets := func() int {
		f.console.mu.Lock()
		defer f.console.mu.Unlock()
		return f.console.artifactGs
	}
	base := gets() // the release's own download
	for i := range 3 {
		f.u.Check(ctx, false)
		f.u.repairCopy(ctx)
		s := f.wantState(api.UpdateFailed, api.UpdateReasonInternal)
		if s.TargetVersion != testTarget {
			t.Fatalf("pass %d: status target %s", i, s.TargetVersion)
		}
		f.clock.Add(2 * time.Hour)
	}
	if gets() != base {
		t.Fatalf("downloaded while busy: %d requests", gets()-base)
	}
	if n := f.ev.count(EventNoRollback); n < 1 || n > 4 {
		t.Fatalf("Event 1038 %d times over 6 hours", n)
	}
	f.host.mu.Lock()
	f.host.busy = false
	f.host.mu.Unlock()
	f.clock.Add(copyBusyRetry)
	f.u.repairCopy(ctx)
	f.wantState(api.UpdateUpdated, "")
	if fileExists(f.paths.Handoff()) || gets() == base {
		t.Fatalf("record %v, downloads %d", fileExists(f.paths.Handoff()), gets()-base)
	}
	wantCurrentIs(t, f, f.msi)
}

// The alarm's hour starts afresh with each hand-off: a second hand-off
// whose copy goes missing within the hour of the first one's alarm is
// alarmed too.
func TestASecondMissingRollbackCopyIsAlarmedWithinTheHour(t *testing.T) {
	f := stagedGone(t)
	ctx := context.Background()
	if f.ev.count(EventNoRollback) != 1 {
		t.Fatalf("events %v", f.ev.ids())
	}
	next := msiBytes(t, "0.6.0", 2000)
	f.console.offer(t, f.key, manifestFor("0.6.0", next), next)
	f.u.Check(ctx, false) // the copy of 0.5.0 downloaded again, placed; 0.6.0 found
	f.u.Advance(ctx)
	if h := f.record(); h.To != "0.6.0" {
		t.Fatalf("record to %s", h.To)
	}
	f.u.mu.Lock()
	alarm := f.u.st.CopyAlarmAt
	f.u.mu.Unlock()
	if !alarm.IsZero() {
		t.Fatalf("the alarm time stays after the copy was placed: %v", alarm)
	}
	f.clock.Add(10 * time.Minute)
	f.setPhase(PhaseInstalled, func(h *Handoff) { h.InstallExitCode = ptr(0) })
	f.restart("0.6.0")
	f.u.Startup(ctx)
	if err := os.Remove(f.paths.Staged("cryobackup-agent-0.6.0.msi")); err != nil {
		t.Fatal(err)
	}
	f.u.CheckedIn(f.u.Status())
	if f.ev.count(EventNoRollback) != 2 {
		t.Fatalf("the second hand-off's missing copy is not alarmed: events %v", f.ev.ids())
	}
}

// A record whose MSI name is not a release artifact name is never put into
// a download route: failed/internal, nothing requested.
func TestARecordMSINameOutsideTheArtifactRuleIsNotDownloaded(t *testing.T) {
	for _, c := range []struct {
		name string
		size int64
		sum  string
		ok   bool
	}{
		{"cryobackup-agent-0.5.0.msi", 1, strings.Repeat("a", 64), true},
		{"a.msi", release.MaxArtifactSize, strings.Repeat("0", 64), true},
		{".msi", 1, strings.Repeat("a", 64), false},
		{"x.exe", 1, strings.Repeat("a", 64), false},
		{"a b.msi", 1, strings.Repeat("a", 64), false},
		{"..%2f.msi", 1, strings.Repeat("a", 64), false},
		{strings.Repeat("a", 125) + ".msi", 1, strings.Repeat("a", 64), false},
		{"a.msi", 0, strings.Repeat("a", 64), false},
		{"a.msi", release.MaxArtifactSize + 1, strings.Repeat("a", 64), false},
		{"a.msi", 1, strings.Repeat("A", 64), false},
		{"a.msi", 1, strings.Repeat("a", 63), false},
	} {
		if got := validArtifact(c.name, c.size, c.sum); got != c.ok {
			t.Errorf("validArtifact(%q, %d, %q) = %v", c.name, c.size, c.sum, got)
		}
	}
	f := stagedGone(t)
	f.console.mu.Lock()
	base := f.console.artifactGs
	f.console.mu.Unlock()
	f.console.set(func(c *fakeConsole) { c.resp = nil })
	f.setPhase(PhaseConfirmed, func(h *Handoff) { h.MSI = filepath.Join(f.paths.StagingDir(), "evil name.msi") })
	f.restart(testTarget)
	f.u.Startup(context.Background())
	f.u.Check(context.Background(), false)
	f.wantState(api.UpdateFailed, api.UpdateReasonInternal)
	f.console.mu.Lock()
	gets := f.console.artifactGs - base
	f.console.mu.Unlock()
	if gets != 0 {
		t.Fatalf("%d artifact requests for a name outside the rule", gets)
	}
}
