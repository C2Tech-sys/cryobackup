package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/config"
	"github.com/c2tech-sys/cryobackup/internal/console/fixtures"
	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/console/jobs"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// updatesOnApp builds a serve console with agent updates on: an empty releases directory and one
// trusted release key.
func updatesOnApp(t *testing.T) *App {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := release.NewPublicKey(pub)
	cfg, _ := drillConfig(t, false)
	cfg.ReleasesDir, cfg.ReleasePublicKeys = t.TempDir(), k.String()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	app, _ := buildDrill(t, cfg)
	return app
}

// ADR 0041: the evaluator, the admin API and the pages read one Releases, built with
// release-check; each pass of the job refreshes the scan the page and C16 read, and the job's
// row is what C16b judges.
func TestReleasesAreOneSourceAndFollowTheJob(t *testing.T) {
	if health.ReleaseCheckJob != jobs.NameReleaseCheck {
		t.Fatalf("health.ReleaseCheckJob %q, jobs.NameReleaseCheck %q", health.ReleaseCheckJob, jobs.NameReleaseCheck)
	}
	app := updatesOnApp(t)
	if app.Releases == nil || app.Admin.Fleet.Releases != app.Releases || app.UI.Fleet.Releases != app.Releases || app.Releases.ScanNow == nil {
		t.Fatalf("releases not shared: app %p admin %p ui %p", app.Releases, app.Admin.Fleet.Releases, app.UI.Fleet.Releases)
	}
	ctx := context.Background()
	// Before release-check's first pass: C16b, never ran.
	if p := serveProbeFacts(t, app, false); p.Release == nil || p.Release.NotInBuild || p.Release.CheckedAt != 0 {
		t.Fatalf("before the first pass: %+v", p.Release)
	}
	// A manifest without its signature is rejected; the job's pass refreshes the scan.
	if err := os.WriteFile(filepath.Join(app.Cfg.ReleasesDir, "CryoBackup-1.0.0.manifest.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ran, err := app.Runner.RunOnce(ctx, jobs.NameReleaseCheck); !ran || err != nil {
		t.Fatalf("release-check: ran %v, %v", ran, err)
	}
	rep := app.Releases.Report(ctx)
	if len(rep.Rejected) != 1 || rep.Rejected[0].File != "CryoBackup-1.0.0.manifest.json" || rep.Rejected[0].Reason != "signature_missing" {
		t.Fatalf("scan after the pass: %+v", rep)
	}
	if strings.Contains(rep.Rejected[0].Detail, app.Cfg.ReleasesDir) {
		t.Fatalf("a rejected file names the releases directory: %q", rep.Rejected[0].Detail)
	}
	p := serveProbeFacts(t, app, false)
	if p.Release.CheckedAt == 0 || !p.Release.Rejected || p.Release.FailedClass != "" {
		t.Fatalf("after the pass: %+v", p.Release)
	}
	f, err := app.Admin.Fleet.Alarms(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var c16 bool
	for _, b := range f.View.Banners {
		c16 = c16 || b.ID == "C16"
	}
	if !c16 {
		t.Fatalf("no C16 with a rejected file: %+v", f.View.Banners)
	}
}

// Fixtures mode has the fictional update world: the releases, the pilot ring and the update
// states (fixtures.SeedUpdates), and a releases directory with one rejected file that Scan now
// reads again. No job runs, so the release-check row is fixtures.ReleaseCheckJob.
func TestFixturesHaveTheUpdateWorld(t *testing.T) {
	cfg := config.Default()
	cfg.Resolve()
	cfg.Fixtures = true
	cfg.AdminListen = "127.0.0.1:0"
	app, err := Build(context.Background(), cfg, BuildOptions{FixturesPassword: "fixtures-pass-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	ctx := context.Background()
	if app.Releases == nil || app.Admin.Fleet.Releases != app.Releases || app.ReleaseCheck != nil {
		t.Fatalf("fixtures releases %p admin %p job %+v", app.Releases, app.Admin.Fleet.Releases, app.ReleaseCheck)
	}
	list, err := app.Store.ListReleases(ctx, store.ScopeAll())
	if err != nil {
		t.Fatal(err)
	}
	var versions []string
	for _, r := range list {
		v := r.Version + "/" + r.Channel
		if r.Withdrawn() {
			v += "/withdrawn"
		}
		versions = append(versions, v)
	}
	if strings.Join(versions, ",") != "1.5.0/pilot,1.4.2/stable,1.3.9/stable/withdrawn" {
		t.Fatalf("fixture releases %v", versions)
	}
	app.Releases.ScanNow()
	if rep := app.Releases.Report(ctx); len(rep.Rejected) != 1 || rep.Rejected[0].File != fixtures.ReleaseRejectedFile {
		t.Fatalf("fixture directory %+v", rep)
	}
	p := serveProbeFacts(t, app, false)
	if p.Release == nil || p.Release.NotInBuild || p.Release.CheckedAt == 0 || !p.Release.Rejected {
		t.Fatalf("fixture release facts %+v", p.Release)
	}
}
