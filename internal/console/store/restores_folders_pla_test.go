package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Operator ruling A on ADR 0035 (2026-12-09): a folders-only success closes
// the device restore delivered, with empty_folders in its progress document
// (no schema change) and its audit row. The console keeps the number only on
// the shape the agent API accepts: a success with no file counted.
func TestDeviceRestoreKeepsEmptyFolders(t *testing.T) {
	for _, c := range []struct {
		name    string
		outcome string
		stats   string
		status  string
		want    int64
	}{
		{"folders-only success", "success", `{"empty_folders":4}`, "delivered", 4},
		{"success with files (never sent so)", "success", `{"files_restored":2,"empty_folders":4}`, "delivered", 0},
		{"failed (never sent so)", "failed", `{"restore_result":"other","empty_folders":4}`, "failed", 0},
		{"older agent, files only", "success", `{"files_restored":2}`, "delivered", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := seed(t)
			row, _, err := w.s.CreateDeviceRestoreAudited(w.ctx, ScopeAll(), p22Input(w.devA.ID, t0.Add(24*time.Hour)), p22Actor())
			ok(t, err)
			fin := t0
			rec := RunInput{ID: row.ID, Kind: "restore", Trigger: "manual", StartedAt: t0.Add(-time.Minute), FinishedAt: &fin, Outcome: c.outcome,
				Stats: []byte(c.stats)}
			wantStatus(t, ingest(t, w, w.devA.ID, rec)[0], IngestCreated, "")
			closed := must[RestoreRequest](t)(w.s.GetRestoreRequest(w.ctx, ScopeAll(), row.ID))
			var prog DeviceRestoreProgress
			if err := json.Unmarshal(closed.Progress, &prog); err != nil || closed.Status != c.status || prog.EmptyFolders != c.want {
				t.Fatalf("closed %s progress %s, want %s with empty_folders %d", closed.Status, closed.Progress, c.status, c.want)
			}
			if c.want == 0 && strings.Contains(string(closed.Progress), "empty_folders") {
				t.Fatalf("the progress document names empty folders: %s", closed.Progress)
			}
			rows := p22Audit(t, w, "restore.finish", row.ID)
			if len(rows) != 1 {
				t.Fatalf("%d finish audit rows", len(rows))
			}
			if c.want > 0 && !strings.Contains(string(rows[0].Details), `"empty_folders":4`) {
				t.Fatalf("audit details lack empty_folders: %s", rows[0].Details)
			}
		})
	}
}
