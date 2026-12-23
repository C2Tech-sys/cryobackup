package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"path/filepath"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/config"
	"github.com/c2tech-sys/cryobackup/internal/console/fixtures"
	"github.com/c2tech-sys/cryobackup/internal/console/jobs"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// ADR 0041 wiring: releases_dir and release_public_keys reach the agent API and the
// release-check job; a configured directory that does not exist stops the start; updates off
// leaves the directory empty and schedules no release-check; a drill copy reads no directory
// and schedules no release-check either.
func TestBuildWiresTheReleaseConfig(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := release.NewPublicKey(pub)

	off, _ := drillConfig(t, false)
	app, _ := buildDrill(t, off)
	if app.Agent.ReleasesDir != "" || app.ReleaseCheck != nil || hasJob(app, jobs.NameReleaseCheck) {
		t.Fatalf("updates off: agent dir %q, job %+v", app.Agent.ReleasesDir, app.ReleaseCheck)
	}

	on, _ := drillConfig(t, false)
	on.ReleasesDir, on.ReleasePublicKeys = t.TempDir(), k.String()
	if err := on.Validate(); err != nil {
		t.Fatal(err)
	}
	app, _ = buildDrill(t, on)
	if app.Agent.ReleasesDir != on.ReleasesDir || app.ReleaseCheck == nil || app.ReleaseCheck.Dir != on.ReleasesDir || len(app.ReleaseCheck.Keys) != 1 ||
		app.ReleaseCheck.Sig == nil || !hasJob(app, jobs.NameReleaseCheck) {
		t.Fatalf("updates on: agent dir %q, job %+v", app.Agent.ReleasesDir, app.ReleaseCheck)
	}

	missing, _ := drillConfig(t, false)
	missing.ReleasesDir, missing.ReleasePublicKeys = filepath.Join(t.TempDir(), "nope"), k.String()
	if app, err := Build(context.Background(), missing, BuildOptions{Backend: &fixtures.Backend{}}); !errors.Is(err, config.ErrReleasesDir) {
		if app != nil {
			app.Close()
		}
		t.Fatalf("a missing releases_dir: %v, want config.ErrReleasesDir", err)
	}

	drill, _ := drillConfig(t, true)
	drill.ReleasesDir, drill.ReleasePublicKeys = filepath.Join(t.TempDir(), "nope"), k.String()
	app, _ = buildDrill(t, drill)
	if app.Agent.ReleasesDir != "" || app.ReleaseCheck != nil || hasJob(app, jobs.NameReleaseCheck) {
		t.Fatalf("drill: agent dir %q, release-check scheduled %v", app.Agent.ReleasesDir, hasJob(app, jobs.NameReleaseCheck))
	}
}

func hasJob(app *App, name string) bool {
	for _, n := range app.Runner.Names() {
		if n == name {
			return true
		}
	}
	return false
}
