package restores

import (
	"encoding/json"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// Operator ruling A on ADR 0035 (2026-12-09): a delivered restore of a
// selection that held only empty folders says so; any file count wins over
// it, and a failed restore keeps its own words.
func TestEmptyFoldersWording(t *testing.T) {
	for _, c := range []struct {
		restored, skipped, empty int64
		want                     string
	}{
		{0, 0, 3, EmptyFoldersText},
		{0, 0, 0, "0 restored"},
		{2, 0, 3, "2 restored"},
		{0, 1, 3, "1 skipped"},
	} {
		if got := OutcomeCountsText(c.restored, c.skipped, nil, c.empty); got != c.want {
			t.Errorf("OutcomeCountsText(%d, %d, nil, %d) = %q, want %q", c.restored, c.skipped, c.empty, got, c.want)
		}
	}
	row := func(prog store.DeviceRestoreProgress, status, class string) store.RestoreRequest {
		b, _ := json.Marshal(prog)
		return store.RestoreRequest{Mode: store.RestoreModeDevicePath, Status: status, ErrorClass: class, Progress: b}
	}
	for _, c := range []struct {
		r    store.RestoreRequest
		want string
	}{
		{row(store.DeviceRestoreProgress{Outcome: "success", EmptyFolders: 3}, "delivered", ""),
			"RESTORED: 0 files · the selection held only empty folders (recreated where missing)."},
		{row(store.DeviceRestoreProgress{Outcome: "failed"}, "failed", "other"), "FAILED (other)."},
		{row(store.DeviceRestoreProgress{Outcome: "interrupted", ClosedBy: store.RestoreClosedAgentSilent,
			Late: &store.DeviceRestoreLate{Outcome: "success", Status: "delivered", EmptyFolders: 3}}, "failed", "interrupted"),
			"FAILED: the device stopped reporting this restore, so the console closed it as interrupted. What it restored is unknown. The device reported it later: restored, 0 files · the selection held only empty folders (recreated where missing)."},
	} {
		if oc := DescribeOutcome(c.r); oc.Text != c.want {
			t.Errorf("DescribeOutcome = %q\n want %q", oc.Text, c.want)
		}
	}
}
