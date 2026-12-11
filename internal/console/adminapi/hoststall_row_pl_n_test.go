package adminapi

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// PL-N: the "host" row of the System health page, and overall, follow the host-stall detector
// (health.HostWatch.Status, the one source the host_stalled banner also reads).

// hostWatchWith runs a detector over a scripted clock that starts at base: a few quiet wakes, then n
// stalls of 40 s (a 45 s gap for a 5 s wake), each followed by quiet wakes. It returns the detector and
// the wall time of its last wake. The first stall began at base+20 s.
func hostWatchWith(t *testing.T, base time.Time, n int) (*health.HostWatch, time.Time) {
	t.Helper()
	type step struct{ mono, wall time.Duration }
	quiet := step{5 * time.Second, 5 * time.Second}
	script := []step{quiet, quiet, quiet, quiet}
	for i := 0; i < n; i++ {
		script = append(script, step{45 * time.Second, 45 * time.Second}, quiet, quiet)
	}
	mono, wall, i := time.Duration(0), base, 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &health.HostWatch{
		Threshold: 30 * time.Second,
		Now:       func() (time.Duration, time.Time) { return mono, wall },
		Wait: func(ctx context.Context, d time.Duration) bool {
			if i >= len(script) {
				cancel()
				return false
			}
			mono += script[i].mono
			wall = wall.Add(script[i].wall)
			i++
			return ctx.Err() == nil
		},
	}
	w.Run(ctx)
	return w, wall
}

// hostRowFacts is fullEvidence with the host line and banner of w, as a serving console builds them.
func hostRowFacts(w *health.HostWatch, now time.Time, loc *time.Location) healthFacts {
	ran, next := now.Add(-time.Minute), now.Add(time.Hour)
	f := fullEvidence(now, &ran, &next)
	st, text := w.Line(now, loc)
	f.Host = &hostFacts{Status: st, Text: text}
	f.Banners = w.Banners(now, loc)
	return f
}

func TestPLNHostRowFollowsTheStallCountAndOverallFollowsTheRow(t *testing.T) {
	base := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		stalls  int
		status  string
		overall string
		detail  string // "" for none
	}{
		{0, statusOK, statusOK, "no host stall in the last 24 h"},
		{1, statusWarn, statusWarn, "the host stalled 40 s at 8:00 AM UTC, 1 stall in 24 h"},
		{2, statusWarn, statusWarn, "2 stalls in 24 h"},
		{3, statusFailed, statusFailed, "3 stalls in 24 h"},
		{4, statusFailed, statusFailed, "4 stalls in 24 h"},
	} {
		w, now := hostWatchWith(t, base, tc.stalls)
		f := hostRowFacts(w, now, time.UTC)
		comps := buildComponents(f)
		var row *SystemComponentJSON
		for i := range comps {
			if comps[i].ID == "host" {
				row = &comps[i]
			}
		}
		if row == nil {
			t.Fatalf("%d stalls: no host row among %d rows", tc.stalls, len(comps))
		}
		if row.Label != "Host" || row.Status != tc.status {
			t.Errorf("%d stalls: host row %+v, want %s", tc.stalls, *row, tc.status)
		}
		if !strings.Contains(row.Detail, tc.detail) {
			t.Errorf("%d stalls: detail %q, want it to contain %q", tc.stalls, row.Detail, tc.detail)
		}
		if tc.stalls > 0 && (len(row.Banners) != 1 || row.Banners[0] != health.BannerHostStalled || row.CheckedAt == nil) {
			t.Errorf("%d stalls: the row does not carry its banner and a checked_at: %+v", tc.stalls, *row)
		}
		if tc.stalls == 0 && (len(row.Banners) != 0 || row.CheckedAt == nil) {
			t.Errorf("0 stalls: ok row %+v should carry no banner and a checked_at", *row)
		}
		if got := overallOf(comps); got != tc.overall {
			t.Errorf("%d stalls: overall = %s, want %s (every other row is ok)", tc.stalls, got, tc.overall)
		}
	}
}

// The row's wording is in the display zone, the way the banner words its time.
func TestPLNHostRowWordsItsTimeInTheDisplayZone(t *testing.T) {
	cst := time.FixedZone("CST", -6*3600)
	w, now := hostWatchWith(t, time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC), 1)
	f := hostRowFacts(w, now, cst)
	row := rowsOf(f)["host"]
	// The stall began at 08:00:20 UTC, which is 2:00 AM CST.
	if want := "the host stalled 40 s at 2:00 AM CST, 1 stall in 24 h"; row.Detail != want {
		t.Errorf("detail %q, want %q", row.Detail, want)
	}
	if b := w.Banners(now, cst); len(b) != 1 || !strings.Contains(b[0].Text, "at 2:00 AM CST") {
		t.Fatalf("banner %+v does not word the same time", b)
	}
	// A stall from an earlier day carries the date, as the banner does.
	w, _ = hostWatchWith(t, time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC), 1)
	if _, text := w.Line(time.Date(2026, 12, 10, 7, 0, 0, 0, time.UTC), cst); !strings.Contains(text, "at Wed 9 Dec 2:00 AM CST") {
		t.Errorf("an earlier day: %q", text)
	}
	// Past 24 h the line is ok again.
	if st, text := w.Line(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC), cst); st != health.HostOK || text != "" {
		t.Errorf("a stall 25 h old: %s %q, want ok", st, text)
	}
}

// Fixtures mode runs no detector: the row reads the way every row whose source the console does not
// supply reads (not_checked, and it says so), never ok.
func TestPLNHostRowWithNoDetectorIsNotChecked(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	ran, next := now.Add(-time.Minute), now.Add(time.Hour)
	f := fullEvidence(now, &ran, &next)
	f.Host = nil
	row := rowsOf(f)["host"]
	if row.Status != statusNotChecked || !strings.Contains(row.Detail, "does not supply the host-stall detector") || row.CheckedAt != nil {
		t.Errorf("no detector: %+v", row)
	}
}

// A banner alone (a detector that raised host_stalled while its line read ok, which cannot happen
// while both read one Status) still keeps the row off ok: the banner mapping is the floor.
func TestPLNHostBannerAloneKeepsTheRowOffOK(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	ran, next := now.Add(-time.Minute), now.Add(time.Hour)
	for sev, want := range map[state.Severity]string{state.SeverityAlarm: statusWarn, state.SeverityCritical: statusFailed} {
		f := fullEvidence(now, &ran, &next)
		f.Banners = []state.Banner{{ID: health.BannerHostStalled, Severity: sev}}
		if row := rowsOf(f)["host"]; row.Status != want {
			t.Errorf("banner severity %v: row %+v, want %s", sev, row, want)
		}
	}
}

// The API: GET /api/v1/system/health carries the row and overall follows it.
func TestPLNSystemHealthAPICarriesTheHostRow(t *testing.T) {
	e := newEnv(t)
	owner := e.login("admin", pw)
	host := func() (SystemHealthResponse, SystemComponentJSON) {
		h := decode[SystemHealthResponse](t, mustGet(e, "/api/v1/system/health", owner))
		for _, c := range h.Components {
			if c.ID == "host" {
				return h, c
			}
		}
		t.Fatalf("GET system/health lists no host row: %+v", h.Components)
		return h, SystemComponentJSON{}
	}
	// Fixtures mode: no detector. The row is there and says it is not supplied.
	if _, c := host(); c.Status != statusNotChecked || !strings.Contains(c.Detail, "does not supply") {
		t.Errorf("no detector: %+v", c)
	}
	// A serving console: the detector wired into the evaluator (the banner) and into the API (the row).
	cst := time.FixedZone("CST", -6*3600)
	e.svc.Loc = cst
	e.svc.Fleet.DisplayLoc = func() *time.Location { return cst }
	w, _ := hostWatchWith(t, e.clk.Now().Add(-3*time.Hour).Truncate(time.Minute), 0)
	e.svc.HostLine, e.svc.Fleet.HostStall = w.Line, w.Banners
	// This env's console raises C00 (self-checks not wired), which takes every row that would read ok to
	// not_checked: the row must read that, and carry no host_stalled banner.
	if h, c := host(); c.Status != statusNotChecked || len(c.Banners) != 0 || !strings.Contains(c.Detail, "C00") {
		t.Errorf("no stall: %+v (overall %s)", c, h.Overall)
	}
	for _, tc := range []struct {
		stalls  int
		status  string
		overall string
		sev     string
	}{{1, statusWarn, statusWarn, "warn"}, {3, statusFailed, statusFailed, "critical"}} {
		w, _ := hostWatchWith(t, e.clk.Now().Add(-3*time.Hour).Truncate(time.Minute), tc.stalls)
		e.svc.HostLine, e.svc.Fleet.HostStall = w.Line, w.Banners
		h, c := host()
		if c.Status != tc.status || !slicesContains(c.Banners, health.BannerHostStalled) || !strings.Contains(c.Detail, "the host stalled 40 s at ") || !strings.Contains(c.Detail, " CST, ") {
			t.Errorf("%d stalls: %+v", tc.stalls, c)
		}
		if h.Overall != tc.overall && h.Overall != statusFailed { // other rows of the fixtures fleet may be worse, never better
			t.Errorf("%d stalls: overall %s, want at least %s", tc.stalls, h.Overall, tc.overall)
		}
		bs := decode[FleetBannersResponse](t, mustGet(e, "/api/v1/fleet/banners", owner)).Banners
		found := false
		for _, b := range bs {
			found = found || b.ID == health.BannerHostStalled && b.Severity == tc.sev
		}
		if !found {
			t.Errorf("%d stalls: the banner %s (%s) is not raised beside the row", tc.stalls, health.BannerHostStalled, tc.sev)
		}
	}
}

func slicesContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
