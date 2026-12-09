package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// ADR 0035 (ticket PL-A): the skip split of a closed device restore is kept
// in its progress document (no schema change: restore_requests.progress is
// JSON), with the audit row; an older agent's record (no split) keeps none; a
// split that does not add up is not kept, so nothing is worded wrong.
func TestDeviceRestoreKeepsTheSkipSplit(t *testing.T) {
	for _, c := range []struct {
		name  string
		stats string
		want  *RestoreSkips
	}{
		{"split", `{"files_restored":3,"files_skipped":4,"files_skipped_by":{"exists":1,"identical":2,"link":1}}`, &RestoreSkips{Exists: 1, Identical: 2, Link: 1}},
		{"older agent, no split", `{"files_restored":3,"files_skipped":4}`, nil},
		{"split that does not add up", `{"files_restored":3,"files_skipped":4,"files_skipped_by":{"exists":1}}`, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := seed(t)
			row, _, err := w.s.CreateDeviceRestoreAudited(w.ctx, ScopeAll(), p22Input(w.devA.ID, t0.Add(24*time.Hour)), p22Actor())
			ok(t, err)
			fin := t0
			rec := RunInput{ID: row.ID, Kind: "restore", Trigger: "manual", StartedAt: t0.Add(-time.Minute), FinishedAt: &fin, Outcome: "success",
				Stats: []byte(c.stats)}
			wantStatus(t, ingest(t, w, w.devA.ID, rec)[0], IngestCreated, "")
			closed := must[RestoreRequest](t)(w.s.GetRestoreRequest(w.ctx, ScopeAll(), row.ID))
			var prog DeviceRestoreProgress
			if err := json.Unmarshal(closed.Progress, &prog); err != nil || closed.Status != "delivered" || prog.FilesSkipped != 4 {
				t.Fatalf("closed %+v progress %s", closed, closed.Progress)
			}
			switch {
			case c.want == nil && prog.SkippedBy != nil:
				t.Fatalf("kept a split %+v", prog.SkippedBy)
			case c.want != nil && (prog.SkippedBy == nil || *prog.SkippedBy != *c.want):
				t.Fatalf("split = %+v, want %+v", prog.SkippedBy, c.want)
			}
			if c.want == nil && strings.Contains(string(closed.Progress), "skipped_by") {
				t.Fatalf("the progress document names a split: %s", closed.Progress)
			}
			rows := p22Audit(t, w, "restore.finish", row.ID)
			if len(rows) != 1 {
				t.Fatalf("%d finish audit rows", len(rows))
			}
			if c.want != nil && !strings.Contains(string(rows[0].Details), `"skipped_by":{"exists":1,"identical":2,"link":1}`) {
				t.Fatalf("audit details lack the split: %s", rows[0].Details)
			}
		})
	}
}
