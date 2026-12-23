package updater

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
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
