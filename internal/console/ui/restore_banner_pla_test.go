package ui

import (
	"context"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/restores"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// The delivered banner of a restore to the original location states a reason
// only for the skip parts the agent reported (ADR 0035, PL-A fix round 1). An
// older agent's bare total gets the neutral sentence in keep and replace mode
// alike: those agents replaced identical files, so "left exactly as they were"
// must never be said of their records.
func TestDeliveredBannerStatesOnlyReportedReasons(t *testing.T) {
	const (
		identical = "Files whose content already matched the snapshot were left exactly as they were and are counted as skipped; their permissions and streams were not repaired."
		exists    = "Files that already existed were kept and are counted as skipped."
		link      = "Links were not restored and are counted as skipped."
		noReason  = "The device's agent does not report why files were skipped, and the console does not guess."
	)
	cases := []struct {
		name    string
		skipped int64
		by      *store.RestoreSkips
		want    string
	}{
		{"nothing skipped", 0, nil, ""},
		{"older agent total", 3, nil, noReason},
		{"split does not add up", 3, &store.RestoreSkips{Exists: 1}, noReason},
		{"negative part", 1, &store.RestoreSkips{Exists: 2, Link: -1}, noReason},
		{"identical only", 2, &store.RestoreSkips{Identical: 2}, identical},
		{"exists only", 2, &store.RestoreSkips{Exists: 2}, exists},
		{"link only", 1, &store.RestoreSkips{Link: 1}, link},
		{"identical and exists", 3, &store.RestoreSkips{Identical: 1, Exists: 2}, identical + " " + exists},
		{"identical and link", 2, &store.RestoreSkips{Identical: 1, Link: 1}, identical + " " + link},
		{"exists and link", 2, &store.RestoreSkips{Exists: 1, Link: 1}, exists + " " + link},
		{"all three", 6, &store.RestoreSkips{Identical: 1, Exists: 2, Link: 3}, identical + " " + exists + " " + link},
	}
	c := fmtCtx{Now: time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC), Loc: time.UTC, Zone: "UTC"}
	for _, mode := range []string{store.RestoreOverwriteNever, store.RestoreOverwriteIfChanged} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				rr := store.RestoreRequest{ID: "r1", Mode: store.RestoreModeDeviceOriginal, Overwrite: mode, Status: "delivered", CreatedAt: c.Now}
				oc := restores.Outcome{FilesRestored: 4, FilesSkipped: tc.skipped, SkippedBy: tc.by}
				var v RestoreView
				(&Service{}).deviceRestoreView(context.Background(), &v, rr, oc, liveFacts{}, c)
				if v.Message != tc.want {
					t.Fatalf("banner message\n got: %q\nwant: %q", v.Message, tc.want)
				}
			})
		}
	}
}
