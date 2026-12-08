package ui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/fixtures"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// PL-J: banner text the engine already worded in the reader's zone (the console's evaluator carries the live
// display zone since PL-G) is not reworded and not labelled twice. The match in retime includes the "UTC"
// label, so a local time that merely contains the UTC digits cannot be corrupted.
func TestPLJ_RetimeLeavesTextAlreadyInTheReadersZone(t *testing.T) {
	t.Parallel()
	now := fixtures.Now()
	chicago := fixtures.Zone()
	at := now.Add(-9 * time.Minute) // 6:33 PM UTC, 1:33 PM CDT
	if got := retime("Gateway unreachable. Last OK 1:33 PM CDT.", at, now, chicago); got != "Gateway unreachable. Last OK 1:33 PM CDT." {
		t.Errorf("text already in the display zone was reworded: %q", got)
	}
	// A zone ten hours ahead: 01:30 UTC is 11:30 AM there, and "1:30 AM" is a substring of "11:30 AM". A match
	// without the label would turn "11:30 AM AEST" into "11" + the reworded time.
	brisbane := time.FixedZone("AEST", 10*3600)
	n := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	a := time.Date(2026, 12, 8, 1, 30, 0, 0, time.UTC)
	if got := retime("It was due by 11:30 AM AEST.", a, n, brisbane); got != "It was due by 11:30 AM AEST." {
		t.Errorf("a local time containing the UTC digits was corrupted: %q", got)
	}
	// UTC text read in a UTC display zone is the same words.
	if got := retime("Last OK 6:33 PM UTC.", at, now, time.UTC); got != "Last OK 6:33 PM UTC." {
		t.Errorf("UTC to UTC: %q", got)
	}
}

// The real wiring: an evaluator that carries the display zone words the banner in it, and the pages show that
// one label, once.
func TestPLJ_ABannerWordedInTheDisplayZoneIsShownWithOneLabel(t *testing.T) {
	t.Parallel()
	e := newEnv(t) // display zone America/Chicago; the clock is 1:42:10 PM CDT
	e.login()
	now := fixtures.Now()
	at := func(d time.Duration) state.Millis { return state.Millis(now.Add(-d).UnixMilli()) }
	e.svc.Fleet.DisplayLoc = func() *time.Location { return fixtures.Zone() }
	e.svc.Fleet.Probes = func() state.ProbeFacts {
		return state.ProbeFacts{Wired: true, ProberInterval: time.Minute, Gateway: &state.ProbeRun{LastRunAt: at(10 * time.Second), LastOKAt: at(9 * time.Minute), ConsecutiveFailures: 4}}
	}
	f, err := e.svc.Fleet.Fleet(e.svc.withDisplay(context.Background()), store.ScopeAll())
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for _, b := range f.View.Banners {
		if b.ID == "C01" {
			text = b.Text
		}
	}
	if want := "Gateway unreachable: no agent can back up. Last OK 1:33 PM CDT."; text != want {
		t.Fatalf("the engine text = %q, want %q", text, want)
	}
	for _, path := range []string{"/", "/system"} {
		page := e.page(path, 200)
		if !strings.Contains(page, "Last OK 1:33 PM CDT.") || strings.Contains(page, "CDT CDT") || strings.Contains(page, "6:33 PM") {
			t.Errorf("%s does not show the last OK time once, in CDT", path)
		}
	}
}
