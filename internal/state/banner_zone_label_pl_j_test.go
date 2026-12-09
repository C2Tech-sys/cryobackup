package state

import (
	"strings"
	"testing"
	"time"
)

// PL-J: every clock time a banner words carries the display zone's abbreviation at that instant, so "7:30 AM"
// is never a bare number the reader must place in a zone. The label is Go's own "MST" layout (the digest
// header uses the same), read per instant: CST in winter, CDT in summer, "+03" where the zone has no letters.
func TestPLJ_BannerTimesCarryTheZoneLabel(t *testing.T) {
	t.Parallel()
	c14 := func(t *testing.T, zone *time.Location, now time.Time) string {
		t.Helper()
		w := healthyFleet(1, 1)
		w.DisplayZone = zone
		w.Probes = ProbeFacts{Digest: &DigestFacts{LocalTime: "07:00"}} // never sent: C14 once 07:30 passes
		b, ok := findBanner(Evaluate(w, now), "C14")
		if !ok {
			t.Fatalf("no C14 at %s in %v", now, zone)
		}
		return b.Text
	}
	chi := zone(t, "America/Chicago")
	cases := []struct {
		name string
		zone *time.Location
		now  time.Time
		want string
	}{
		{"winter_CST", chi, time.Date(2026, 12, 8, 13, 31, 0, 0, time.UTC), "It was due by 7:30 AM CST."},
		{"summer_CDT", chi, time.Date(2026, 7, 8, 12, 31, 0, 0, time.UTC), "It was due by 7:30 AM CDT."},
		{"utc_default_is_labelled", nil, time.Date(2026, 12, 8, 7, 31, 0, 0, time.UTC), "It was due by 7:30 AM UTC."},
		{"no_letters_abbreviation", time.FixedZone("+03", 3*3600), time.Date(2026, 12, 8, 4, 31, 0, 0, time.UTC), "It was due by 7:30 AM +03."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := c14(t, tc.zone, tc.now); !strings.HasSuffix(got, tc.want) {
				t.Errorf("C14 text = %q, want it to end %q", got, tc.want)
			}
		})
	}

	// A time on another day keeps the weekday and date and the label of THAT instant: the zone's abbreviation
	// changes across a DST edge, and a time from before the edge must not wear today's label.
	t.Run("other_day_wears_its_own_label", func(t *testing.T) {
		c := bannerCtx{now: time.Date(2026, 11, 2, 18, 0, 0, 0, time.UTC), loc: chi} // Mon 2 Nov, CST
		got := c.clock(time.Date(2026, 10, 31, 15, 0, 0, 0, time.UTC))               // Sat 31 Oct, still CDT
		if got != "Sat 31 Oct 10:00 AM CDT" {
			t.Errorf("clock = %q, want %q", got, "Sat 31 Oct 10:00 AM CDT")
		}
		if got := c.clock(c.now); got != "12:00 PM CST" {
			t.Errorf("same-day clock = %q, want %q", got, "12:00 PM CST")
		}
	})
}
