package agent

import (
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/agent/restoreplace"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// Operator ruling A on ADR 0035 (2026-12-09): the verdict of a restore that
// placed no file. A folders-only selection succeeds with empty_folders only
// on evidence; every doubt keeps today's FAILED.
func TestEmptyFoldersVerdict(t *testing.T) {
	folders := func(n int64) restoreplace.Counts { return restoreplace.Counts{Folders: n} }
	// Two selected empty folders and their two parents, as restic 0.19.1
	// counts them: files_restored 4 (parents included), total_files 2.
	ok := restoreOutcome{acceptEmpty: true, runs: 2, counts: folders(4), resticRestored: 4, resticItems: 2}
	cases := []struct {
		name    string
		mut     func(o *restoreOutcome)
		outcome restic.Outcome
		result  api.RestoreResultClass
		empty   int64
	}{
		{"folders only", func(o *restoreOutcome) {}, restic.OutcomeSuccess, "", 4},
		{"older console", func(o *restoreOutcome) { o.acceptEmpty = false }, restic.OutcomeFailed, api.RestoreResultOther, 0},
		{"a vanished zero-byte file: files_restored one over the folders", func(o *restoreOutcome) { o.resticRestored = 5 }, restic.OutcomeFailed, api.RestoreResultOther, 0},
		{"the verifier's case: one parent, one vanished zero-byte file", func(o *restoreOutcome) {
			o.counts, o.resticRestored, o.resticItems = folders(1), 2, 1
		}, restic.OutcomeFailed, api.RestoreResultOther, 0},
		{"a folder restic did not make: files_restored under the folders", func(o *restoreOutcome) { o.resticRestored = 3 }, restic.OutcomeFailed, api.RestoreResultOther, 0},
		{"total_files over the folders", func(o *restoreOutcome) { o.resticItems = 5 }, restic.OutcomeFailed, api.RestoreResultOther, 0},
		{"a run exited non-zero", func(o *restoreOutcome) { o.resticNonZero = true }, restic.OutcomeFailed, api.RestoreResultOther, 0},
		{"restic wrote bytes", func(o *restoreOutcome) { o.resticBytes = 1 }, restic.OutcomeFailed, api.RestoreResultOther, 0},
		{"no restic summary", func(o *restoreOutcome) { o.resticUnknown = true }, restic.OutcomeFailed, api.RestoreResultOther, 0},
		{"restic restored nothing", func(o *restoreOutcome) { o.resticRestored, o.resticItems = 0, 0 }, restic.OutcomeFailed, api.RestoreResultOther, 0},
		{"no folder found", func(o *restoreOutcome) { o.counts = folders(0) }, restic.OutcomeFailed, api.RestoreResultOther, 0},
		{"a run matched nothing", func(o *restoreOutcome) { o.nothing = 1 }, restic.OutcomeFailed, api.RestoreResultOther, 0},
		{"an error was counted", func(o *restoreOutcome) { o.counts.Add(restoreplace.ClassTargetLocked, 1) }, restic.OutcomeFailed, api.RestoreResultTargetLocked, 0},
		{"an alarm was raised", func(o *restoreOutcome) { o.counts.Alarms = 1 }, restic.OutcomeFailed, api.RestoreResultOther, 0},
		{"a run-level class", func(o *restoreOutcome) { o.fatal = api.RestoreResultRepoUnreachable }, restic.OutcomeFailed, api.RestoreResultRepoUnreachable, 0},
		{"mixed: a file restored", func(o *restoreOutcome) {
			o.counts.Restored, o.resticRestored, o.resticItems, o.resticBytes = 1, 5, 3, 10
		}, restic.OutcomeSuccess, "", 0},
		{"mixed: a file kept", func(o *restoreOutcome) { o.counts.Skip(restoreplace.SkipExists, 1, 10); o.resticRestored = 5 }, restic.OutcomeSuccess, "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := ok
			tc.mut(&o)
			outcome, st := restoreVerdict(o)
			if outcome != tc.outcome || st.RestoreResult != tc.result || st.EmptyFolders != tc.empty {
				t.Fatalf("verdict %s / %+v; want %s, result %q, empty_folders %d", outcome, st, tc.outcome, tc.result, tc.empty)
			}
			if tc.empty > 0 && (st.FilesRestored != 0 || st.FilesSkipped != 0 || st.FilesSkippedBy != nil || len(st.RestoreErrors) != 0) {
				t.Fatalf("a folders-only success carries counts: %+v", st)
			}
			// Whatever the verdict, the closed record validates.
			if err := restoreRecord(o).Validate(); err != nil {
				t.Fatalf("the closed record does not validate: %v", err)
			}
		})
	}
}
