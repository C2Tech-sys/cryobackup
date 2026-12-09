package health

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// PL-G: the banner checks run in the operator's display zone, not UTC. On the 2026-12-08 production
// console the 07:00 digest (America/Chicago, digest_local_time 07:00) was sent at 07:00 CST and the
// same render carried CRITICAL C14 "was due by 7:30 AM", because the evaluator read 07:00 as 07:00 UTC.

func chicago(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	return loc
}

// digestEval is an Evaluator whose probe facts carry only a digest check (07:00, last sent at lastSent;
// zero means never), with the clock at now and the display zone from zone (nil leaves it unset).
func digestEval(t *testing.T, now, lastSent time.Time, zone func() *time.Location) *Evaluator {
	t.Helper()
	e, c := newEval(t)
	c.t = now
	var sent state.Millis
	if !lastSent.IsZero() {
		sent = state.Millis(lastSent.UnixMilli())
	}
	e.Probes = func() state.ProbeFacts {
		return state.ProbeFacts{Wired: true, Digest: &state.DigestFacts{LocalTime: "07:00", LastSentAt: sent}}
	}
	e.DisplayLoc = zone
	return e
}

func banner(f Fleet, id string) *state.Banner {
	for i := range f.View.Banners {
		if f.View.Banners[i].ID == id {
			return &f.View.Banners[i]
		}
	}
	return nil
}

func TestC14UsesTheDisplayZoneNotUTC(t *testing.T) {
	loc := chicago(t)
	yesterday := time.Date(2026, 12, 7, 7, 0, 26, 0, loc)
	for _, tc := range []struct {
		name string
		now  time.Time
		sent time.Time
		want bool // C14 expected
	}{
		{"the real render instant: 07:00:00 CST, sent yesterday", time.Date(2026, 12, 8, 7, 0, 0, 0, loc), yesterday, false},
		{"02:00 CST, before the day's digest is due", time.Date(2026, 12, 8, 2, 0, 0, 0, loc), yesterday, false},
		{"07:31 CST, no digest today", time.Date(2026, 12, 8, 7, 31, 0, 0, loc), yesterday, true},
		{"07:31 CST, digest sent at 07:00:26 today", time.Date(2026, 12, 8, 7, 31, 0, 0, loc), time.Date(2026, 12, 8, 7, 0, 26, 0, loc), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := digestEval(t, tc.now, tc.sent, func() *time.Location { return loc })
			f, err := e.Alarms(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			b := banner(f, "C14")
			if (b != nil) != tc.want {
				t.Fatalf("C14 present=%v, want %v (banners %s)", b != nil, tc.want, ids(f.View.Banners))
			}
			// The text carries the zone label (PL-J), so it tells the display zone from UTC by itself.
			if b != nil && !strings.HasSuffix(b.Text, "due by 7:30 AM CST.") {
				t.Fatalf("C14 must cite 7:30 AM CST in the display zone: %q", b.Text)
			}
			if want := time.Date(2026, 12, 8, 13, 30, 0, 0, time.UTC); b != nil && !b.At.Equal(want) {
				t.Fatalf("C14 due time = %v, want %v (07:30 CST)", b.At, want)
			}
		})
	}
}

// Unset zone keeps today's behaviour: UTC (unit tests and tools that build an Evaluator without one).
func TestNilDisplayZoneStaysUTC(t *testing.T) {
	now := time.Date(2026, 12, 8, 7, 31, 0, 0, time.UTC)
	e := digestEval(t, now, time.Date(2026, 12, 7, 7, 0, 26, 0, time.UTC), nil)
	f, err := e.Alarms(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if b := banner(f, "C14"); b == nil || !strings.HasSuffix(b.Text, "due by 7:30 AM UTC.") {
		t.Fatalf("UTC 07:31 with no digest today must raise C14 at 7:30 AM UTC, got %v", b)
	}
}

// The zone is read per evaluation: an owner's change in settings applies to the next evaluation, no restart.
func TestDisplayZoneChangeIsSeenByTheNextEvaluation(t *testing.T) {
	loc := chicago(t)
	now := time.Date(2026, 12, 8, 7, 0, 0, 0, loc) // 13:00 UTC
	zone := time.UTC
	e := digestEval(t, now, time.Date(2026, 12, 7, 7, 0, 26, 0, loc), func() *time.Location { return zone })
	eval := func() *state.Banner {
		f, err := e.Fleet(context.Background(), store.ScopeAll())
		if err != nil {
			t.Fatal(err)
		}
		return banner(f, "C14")
	}
	// In UTC the digest is due 07:00 UTC and long overdue at 13:00 UTC: C14 (a correct reading of the UTC zone).
	if eval() == nil {
		t.Fatal("zone UTC: 13:00 UTC, no digest today in UTC terms, C14 expected")
	}
	zone = loc // the owner switches the display zone to Chicago; same Evaluator
	if b := eval(); b != nil {
		t.Fatalf("zone America/Chicago: the digest of 07:00 CST is not overdue at 07:00 CST, got %q", b.Text)
	}
}
