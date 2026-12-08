package cli

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/config"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// PL-G: the one health.Evaluator the console builds (the pages, the API, the alarm evaluator and the
// digest all evaluate through it) carries the live display zone, so banner times of day (C14's
// "due by 7:30 AM") are judged in the operator's zone and not in UTC. Removing the DisplayLoc line in
// Build fails these.

func evaluatorZone(t *testing.T, app *App) string {
	t.Helper()
	ev := app.Admin.Fleet
	if ev == nil || ev.DisplayLoc == nil {
		t.Fatal("the console's Evaluator has no display zone: banner times of day fall back to UTC")
	}
	loc := ev.DisplayLoc()
	if loc == nil {
		t.Fatal("the Evaluator's display zone resolved to nil")
	}
	return loc.String()
}

func TestServeEvaluatorCarriesTheLiveDisplayZone(t *testing.T) {
	app, _ := buildFromInit(t, "America/Chicago", "America/Chicago")
	if app.UI.Fleet != app.Admin.Fleet {
		t.Fatal("the pages and the API evaluate through different Evaluators")
	}
	if got := evaluatorZone(t, app); got != "America/Chicago" {
		t.Fatalf("Evaluator zone %s, want America/Chicago", got)
	}
	// An owner's zone change (the settings page ends in Display.Apply) reaches the next evaluation, no restart.
	app.Display.Apply([]store.SettingChange{{Key: store.SettingDisplayTimezone, New: json.RawMessage(`"Asia/Tokyo"`)}})
	if got := evaluatorZone(t, app); got != "Asia/Tokyo" {
		t.Fatalf("after a zone change the Evaluator zone is %s, want Asia/Tokyo", got)
	}
}

func TestFixturesEvaluatorCarriesTheDisplayZone(t *testing.T) {
	cfg := config.Default()
	cfg.Resolve()
	cfg.Fixtures = true
	cfg.AdminListen = "127.0.0.1:0"
	cfg.DisplayTimezone = "America/Chicago"
	app, err := Build(context.Background(), cfg, BuildOptions{FixturesPassword: "fixtures-pass-1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	if got := evaluatorZone(t, app); got != app.Display.Zone() {
		t.Fatalf("fixtures Evaluator zone %s, want the display zone %s", got, app.Display.Zone())
	}
}
