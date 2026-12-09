package restores

import (
	"encoding/json"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// ADR 0035, Decision 8 (ticket PL-A): the counts read "3 restored · 1 already
// identical · 2 kept (already there) · 1 link not restored", only the parts
// that are not zero; with no split (an older agent) the skipped total is
// worded neutrally and no reason is claimed.
func TestCountsTextEveryCombination(t *testing.T) {
	sk := func(e, i, l int64) *store.RestoreSkips { return &store.RestoreSkips{Exists: e, Identical: i, Link: l} }
	for _, c := range []struct {
		restored, skipped int64
		by                *store.RestoreSkips
		want              string
	}{
		{3, 4, sk(2, 1, 1), "3 restored · 1 already identical · 2 kept (already there) · 1 link not restored"},
		{3, 0, nil, "3 restored"},
		{3, 0, sk(0, 0, 0), "3 restored"},
		{0, 1, sk(0, 1, 0), "1 already identical"},
		{0, 2, sk(2, 0, 0), "2 kept (already there)"},
		{0, 1, sk(0, 0, 1), "1 link not restored"},
		{0, 3, sk(0, 0, 3), "3 links not restored"},
		{5, 3, sk(0, 2, 1), "5 restored · 2 already identical · 1 link not restored"},
		{5, 3, sk(1, 2, 0), "5 restored · 2 already identical · 1 kept (already there)"},
		{5, 3, sk(2, 0, 1), "5 restored · 2 kept (already there) · 1 link not restored"},
		{0, 4, sk(1, 2, 1), "2 already identical · 1 kept (already there) · 1 link not restored"},
		{0, 0, nil, "0 restored"},
		{0, 0, sk(0, 0, 0), "0 restored"},
		// No split: the total, neutral, no reason.
		{12, 3, nil, "12 restored · 3 skipped"},
		{0, 3, nil, "3 skipped"},
		// A split that does not add up is not trusted: neutral.
		{2, 3, sk(1, 0, 0), "2 restored · 3 skipped"},
		{2, 3, sk(-1, 4, 0), "2 restored · 3 skipped"},
	} {
		if got := CountsText(c.restored, c.skipped, c.by); got != c.want {
			t.Errorf("CountsText(%d, %d, %+v) = %q, want %q", c.restored, c.skipped, c.by, got, c.want)
		}
	}
	if got := SkipDetail(3, nil); got != "" {
		t.Errorf("SkipDetail with no split = %q, want empty (no reason claimed)", got)
	}
	if got := SkipDetail(0, sk(0, 0, 0)); got != "" {
		t.Errorf("SkipDetail with nothing skipped = %q", got)
	}
	if got := SkipDetail(2, sk(1, 0, 1)); got != "1 kept (already there) · 1 link not restored" {
		t.Errorf("SkipDetail = %q", got)
	}
}

// The outcome sentence of a delivered device restore uses the words, with and
// without a split, and so does a late report (ADR 0032).
func TestDescribeOutcomeUsesTheSplit(t *testing.T) {
	row := func(prog store.DeviceRestoreProgress, status, class string) store.RestoreRequest {
		b, _ := json.Marshal(prog)
		return store.RestoreRequest{Mode: store.RestoreModeDeviceOriginal, Status: status, ErrorClass: class, Progress: b}
	}
	for _, c := range []struct {
		r    store.RestoreRequest
		want string
	}{
		{row(store.DeviceRestoreProgress{Outcome: "success", FilesRestored: 3, FilesSkipped: 2, SkippedBy: &store.RestoreSkips{Identical: 1, Link: 1}}, "delivered", ""),
			"RESTORED: 3 restored · 1 already identical · 1 link not restored."},
		{row(store.DeviceRestoreProgress{Outcome: "success", FilesRestored: 3, FilesSkipped: 2}, "delivered", ""),
			"RESTORED: 3 restored · 2 skipped."},
		{row(store.DeviceRestoreProgress{Outcome: "partial", FilesRestored: 1, FilesSkipped: 1, SkippedBy: &store.RestoreSkips{Exists: 1},
			Errors: []store.RestoreClassCounted{{Class: "target_locked", Count: 1}}}, "delivered", store.RestoreClassPartial),
			"RESTORED WITH ERRORS: 1 restored · 1 kept (already there). Errors by class: target_locked 1."},
		{row(store.DeviceRestoreProgress{Outcome: "interrupted", ClosedBy: store.RestoreClosedAgentSilent,
			Late: &store.DeviceRestoreLate{Outcome: "success", Status: "delivered", FilesRestored: 2, FilesSkipped: 1, SkippedBy: &store.RestoreSkips{Identical: 1}}}, "failed", "interrupted"),
			"FAILED: the device stopped reporting this restore, so the console closed it as interrupted. What it restored is unknown. The device reported it later: restored, 2 restored · 1 already identical."},
	} {
		oc := DescribeOutcome(c.r)
		if oc.Text != c.want {
			t.Errorf("DescribeOutcome = %q\n want %q", oc.Text, c.want)
		}
	}
}
