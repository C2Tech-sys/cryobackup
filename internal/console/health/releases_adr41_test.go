package health

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/releases"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/release"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// releaseBanners lists the C16 banners of a fleet ("" when none).
func releaseBanners(f Fleet) string {
	var out []string
	for _, b := range f.View.Banners {
		if strings.HasPrefix(b.ID, "C16") {
			out = append(out, b.ID+": "+b.Text)
		}
	}
	return strings.Join(out, " | ")
}

func row(status, class string, finished time.Time) *store.JobState {
	j := &store.JobState{Name: ReleaseCheckJob, LastStatus: status, LastErrorClass: class}
	if !finished.IsZero() {
		j.LastFinishedAt = &finished
	}
	return j
}

// The health matrix of ADR 0041: updates off keeps the NotInBuild marker (nothing judged); with
// updates on, release-check that never ran, ran too long ago or failed is C16b, a rejected file
// is C16, and a fresh clean pass is quiet.
func TestReleaseCheckHealthMatrix(t *testing.T) {
	rejected := func() ([]releases.Result, error) {
		return []releases.Result{{File: "x.manifest.json", Reason: releases.ReasonSignatureMissing, Detail: "The signature file x.manifest.sig is missing."}}, nil
	}
	clean := func() ([]releases.Result, error) { return nil, nil }
	cases := []struct {
		name string
		rel  func(now time.Time) *Releases
		want string // prefix of the C16 banners
	}{
		{"off", func(time.Time) *Releases { return nil }, ""},
		{"on_never_ran", func(time.Time) *Releases { return &Releases{Scan: clean, Job: func() *store.JobState { return nil }} }, "C16b: Release manifests not checked: release-check has not run"},
		{"on_fresh", func(now time.Time) *Releases {
			return &Releases{Scan: clean, Job: func() *store.JobState { return row("ok", "", now.Add(-5*time.Minute)) }}
		}, ""},
		{"on_rejected", func(now time.Time) *Releases {
			return &Releases{Scan: rejected, Job: func() *store.JobState { return row("ok", "", now.Add(-5*time.Minute)) }}
		}, "C16: Release manifest rejected."},
		{"on_stale", func(now time.Time) *Releases {
			return &Releases{Scan: clean, Job: func() *store.JobState { return row("ok", "", now.Add(-2*time.Hour)) }}
		}, "C16b: Release manifests not checked: release-check has not run for 120 min"},
		{"on_failed", func(now time.Time) *Releases {
			return &Releases{Scan: clean, Job: func() *store.JobState { return row("error", "io", now.Add(-5*time.Minute)) }}
		}, "C16b: Release manifests not checked: the newest release-check failed (io)"},
		{"on_unreadable_directory_is_not_a_rejection", func(now time.Time) *Releases {
			return &Releases{Scan: func() ([]releases.Result, error) { return nil, errors.New("gone") },
				Job: func() *store.JobState { return row("ok", "", now.Add(-5*time.Minute)) }}
		}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, k := newEval(t)
			e.Probes = FixtureProbes(k.now)
			e.Releases = c.rel(k.now())
			f, err := e.Fleet(context.Background(), store.ScopeAll())
			if err != nil {
				t.Fatal(err)
			}
			got := releaseBanners(f)
			if (c.want == "") != (got == "") || !strings.HasPrefix(got, c.want) {
				t.Fatalf("C16 banners %q, want %q", got, c.want)
			}
			p := e.ProbeFacts(nil, nil, false)
			if p.Release == nil || p.Release.NotInBuild != (e.Releases == nil) {
				t.Fatalf("release facts %+v with releases %v", p.Release, e.Releases != nil)
			}
			// C16 is a warning: never critical, so the notifier never mails it (only critical banners are).
			for _, b := range f.View.Banners {
				if strings.HasPrefix(b.ID, "C16") && b.Severity >= state.SeverityCritical {
					t.Fatalf("%s is critical: it would be mailed", b.ID)
				}
			}
		})
	}
}

// Without a Job override the release-check row comes from job_state; a read error is "never ran".
func TestReleaseFactsReadJobState(t *testing.T) {
	e, k := newEval(t)
	r := &Releases{Scan: func() ([]releases.Result, error) { return nil, nil }}
	at := k.now().Add(-3 * time.Minute)
	if err := e.Store.RecordJobRun(context.Background(), ReleaseCheckJob, store.JobRun{Status: "ok", StartedAt: at.Add(-time.Second), FinishedAt: at}); err != nil {
		t.Fatal(err)
	}
	rows, err := e.Store.ListJobStates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	f := r.Facts(context.Background(), rows, nil)
	if f.NotInBuild || f.CheckedAt != state.Millis(at.UnixMilli()) || f.Rejected || f.FailedClass != "" {
		t.Fatalf("facts %+v", f)
	}
	if run := r.LastRun(rows, nil, k.now()); run.Never || run.Stale || !run.At.Equal(at.UTC()) {
		t.Fatalf("last run %+v", run)
	}
	if run := r.LastRun(rows, nil, k.now().Add(time.Hour)); !run.Stale {
		t.Fatalf("an hour later the run is not stale: %+v", run)
	}
	if f := r.Facts(context.Background(), nil, errors.New("locked")); f.CheckedAt != 0 {
		t.Fatalf("unreadable job_state %+v", f)
	}
	if run := r.LastRun(nil, errors.New("locked"), k.now()); !run.Never {
		t.Fatalf("unreadable job_state run %+v", run)
	}
}

// Refresh keeps the rejected files by name only (never a path), and lists an accepted file whose version is registered with other bytes as registered_differs.
func TestReleasesRefreshListsRejectedFiles(t *testing.T) {
	e, k := newEval(t)
	ctx := context.Background()
	reg, err := e.Store.GetRelease(ctx, "1.5.0") // LoadFixtures registers one pilot release
	if err != nil {
		t.Fatal(err)
	}
	same := &releases.Release{Manifest: release.Manifest{Version: "1.5.0"}, Raw: reg.Manifest, Signature: reg.Signature}
	other := &releases.Release{Manifest: release.Manifest{Version: "1.5.0"}, Raw: []byte(`{"format":1}`), Signature: reg.Signature}
	unknown := &releases.Release{Manifest: release.Manifest{Version: "9.9.9"}, Raw: []byte(`{}`), Signature: "s"}
	calls := 0
	r := &Releases{Store: e.Store, Clock: k.now, Scan: func() ([]releases.Result, error) {
		calls++
		return []releases.Result{
			{File: "a.manifest.json", Release: same},
			{File: "b.manifest.json", Release: other},
			{File: "c.manifest.json", Release: unknown},
			{File: "d.manifest.json", Reason: releases.ReasonHashMismatch, Detail: "The MSI d.msi is not the file that was signed."},
		}, nil
	}}
	rep := r.Report(ctx) // the first read scans
	if calls != 1 || rep.Files != 4 || len(rep.Rejected) != 2 || rep.Unreadable || !rep.At.Equal(k.now()) {
		t.Fatalf("report %+v after %d scans", rep, calls)
	}
	if got := rep.Rejected[0]; got.File != "b.manifest.json" || got.Reason != ReasonRegisteredDiffers || !strings.Contains(got.Detail, "1.5.0") {
		t.Errorf("registered_differs %+v", got)
	}
	if got := rep.Rejected[1]; got.File != "d.manifest.json" || got.Reason != releases.ReasonHashMismatch {
		t.Errorf("hash mismatch %+v", got)
	}
	if r.Report(ctx); calls != 1 {
		t.Fatalf("a second read scanned again (%d scans): only Refresh rescans", calls)
	}
	r.Refresh(ctx)
	if calls != 2 {
		t.Fatalf("Refresh did not scan (%d)", calls)
	}
	for _, f := range rep.Rejected {
		if strings.ContainsAny(f.File, `/\:`) {
			t.Errorf("a rejected file carries a path: %q", f.File)
		}
	}
}

// The NotInBuild table still names release-check, so the cli guard can check that the marker is
// set exactly while updates are off.
func TestReleaseCheckStaysInTheNotInBuildTable(t *testing.T) {
	if NotInBuild[CheckRelease] != ReleaseCheckJob {
		t.Fatalf("NotInBuild[%s] = %q, want %q", CheckRelease, NotInBuild[CheckRelease], ReleaseCheckJob)
	}
}
