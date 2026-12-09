package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// ADR 0035, Decision 6 (ticket PL-A): the skip split is an additive wire
// field. A new record carries it through JSON unchanged; a record from an
// agent older than ADR 0035 (no files_skipped_by) still decodes and
// validates, with no split; a reader older than the field ignores it.

func TestSkipSplitRoundTrip(t *testing.T) {
	r := okRestoreRun()
	r.Stats.FilesSkippedBy = &RestoreSkips{Exists: 10, Identical: 3, Link: 1} // files_skipped 14
	if err := r.Validate(); err != nil {
		t.Fatalf("a restore with a split is refused: %v", err)
	}
	b, err := json.Marshal(RunsRequest{Runs: []RunRecord{r}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"files_skipped_by":{"exists":10,"identical":3,"link":1}`) {
		t.Fatalf("the split is not on the wire as specified: %s", b)
	}
	var got RunsRequest
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("the decoded batch is refused: %v", err)
	}
	if s := got.Runs[0].Stats.FilesSkippedBy; s == nil || *s != *r.Stats.FilesSkippedBy {
		t.Fatalf("split after the round trip = %+v", s)
	}
	// A reader that predates the field (an older console) reads the total.
	var old struct {
		Runs []struct {
			Stats struct {
				FilesSkipped int64 `json:"files_skipped"`
			} `json:"stats"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(b, &old); err != nil || old.Runs[0].Stats.FilesSkipped != 14 {
		t.Fatalf("an older reader cannot read the total: %v %+v", err, old)
	}
}

// oldAgentRestoreJSON is a closed restore as an agent older than ADR 0035
// sends it: the total skipped, no split.
const oldAgentRestoreJSON = `{"id":"01JB0000000000000000000R01","kind":"restore","trigger":"manual",
"started_at":"2026-12-08T10:00:00Z","finished_at":"2026-12-08T10:01:00Z","outcome":"success","exit_code":0,
"stats":{"files_new":0,"files_changed":0,"files_unmodified":0,"dirs_new":0,"dirs_changed":0,"dirs_unmodified":0,
"total_files_processed":0,"data_added":0,"data_added_packed":0,"total_bytes_processed":0,"total_duration_s":0,
"failed_files":0,"long_run":false,"files_restored":3,"files_skipped":2,"bytes_restored":30},
"attempt":1,"agent_version":"0.4.0"}`

func TestOldAgentRestoreHasNoSplit(t *testing.T) {
	var r RunRecord
	if err := json.Unmarshal([]byte(oldAgentRestoreJSON), &r); err != nil {
		t.Fatal(err)
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("an older agent's restore is refused: %v", err)
	}
	if r.Kind != restic.KindRestore || r.Stats.FilesSkipped != 2 || r.Stats.FilesSkippedBy != nil {
		t.Fatalf("decoded = %s %+v", r.Kind, r.Stats)
	}
	out, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "files_skipped_by") {
		t.Fatalf("a record without a split encodes one: %s", out)
	}
}
