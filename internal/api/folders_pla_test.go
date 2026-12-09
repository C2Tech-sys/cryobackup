package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// Operator ruling A on ADR 0035 (2026-12-09): a folders-only success carries
// empty_folders, and the console's selection says it accepts one. Both fields
// are additive: absent, everything reads as before.

func folderOnlyRun() RunRecord {
	r := okRestoreRun()
	r.Outcome, r.ExitCode = restic.OutcomeSuccess, ptr(0)
	r.Stats = RunStats{EmptyFolders: 4}
	return r
}

func TestEmptyFoldersWire(t *testing.T) {
	r := folderOnlyRun()
	if err := r.Validate(); err != nil {
		t.Fatalf("a folders-only success is refused: %v", err)
	}
	b, err := json.Marshal(RunsRequest{Runs: []RunRecord{r}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"empty_folders":4`) || strings.Contains(string(b), `"files_restored"`) {
		t.Fatalf("the folders-only success is not on the wire as specified: %s", b)
	}
	var got RunsRequest
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if err := got.Validate(); err != nil || got.Runs[0].Stats.EmptyFolders != 4 {
		t.Fatalf("after the round trip: %v %+v", err, got.Runs[0].Stats)
	}
	// Any other record leaves the field out.
	if b, _ := json.Marshal(okRestoreRun()); strings.Contains(string(b), "empty_folders") {
		t.Fatalf("a record with files encodes empty_folders: %s", b)
	}
}

func TestAcceptsEmptyFoldersWire(t *testing.T) {
	sel := okRestoreSelection()
	b, err := json.Marshal(sel)
	if err != nil || !strings.Contains(string(b), `"accepts_empty_folders":true`) {
		t.Fatalf("the flag is not on the wire: %v %s", err, b)
	}
	// An older console's selection (no flag) decodes, validates and does not
	// accept a folders-only success: the agent keeps today's FAILED.
	sel.AcceptsEmptyFolders = false
	old, _ := json.Marshal(sel)
	if strings.Contains(string(old), "accepts_empty_folders") {
		t.Fatalf("an unset flag is on the wire: %s", old)
	}
	var got RestoreSelection
	if err := json.Unmarshal(old, &got); err != nil || got.Validate() != nil || got.AcceptsEmptyFolders {
		t.Fatalf("an older console's selection: %v %+v", err, got)
	}
}
