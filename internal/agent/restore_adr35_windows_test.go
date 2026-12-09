//go:build windows

package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/agent/config"
	"github.com/c2tech-sys/cryobackup/internal/agent/internal/fakerestic"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// ADR 0035 end to end through the executor (ticket PL-A): replace mode skips
// identical files; the counts mean files; the skip split rides the record;
// the device log line and the run report give the same numbers.

// finishedLine is the "restore finished" device-log line of restore id.
type finishedLine struct {
	Outcome          string `json:"outcome"`
	Result           string `json:"result"`
	Restored         int64  `json:"restored"`
	Skipped          int64  `json:"skipped"`
	SkippedExists    int64  `json:"skipped_exists"`
	SkippedIdentical int64  `json:"skipped_identical"`
	SkippedLink      int64  `json:"skipped_link"`
	SideRemoved      *bool  `json:"side_folder_removed"`
}

func (r *restoreRig) finished(t *testing.T, id string) finishedLine {
	t.Helper()
	var got []finishedLine
	for _, l := range strings.Split(readFile(t, config.Layout{Root: r.dir}.AgentLog()), "\n") {
		if !strings.Contains(l, `"msg":"restore finished"`) || !strings.Contains(l, `"restore":"`+id+`"`) {
			continue
		}
		var f finishedLine
		if err := json.Unmarshal([]byte(l), &f); err != nil {
			t.Fatalf("the restore finished line does not parse: %v", err)
		}
		got = append(got, f)
	}
	if len(got) != 1 {
		t.Fatalf("%d restore finished lines for %s, want 1", len(got), id)
	}
	return got[0]
}

// sameAsRecord fails unless the log line says what the record says (Decision 7).
func sameAsRecord(t *testing.T, l finishedLine, rec api.RunRecord, sideRemoved bool) {
	t.Helper()
	var by api.RestoreSkips
	if rec.Stats.FilesSkippedBy != nil {
		by = *rec.Stats.FilesSkippedBy
	}
	if l.Outcome != string(rec.Outcome) || l.Result != string(rec.Stats.RestoreResult) || l.Restored != rec.Stats.FilesRestored ||
		l.Skipped != rec.Stats.FilesSkipped || l.SkippedExists != by.Exists || l.SkippedIdentical != by.Identical || l.SkippedLink != by.Link ||
		l.SideRemoved == nil || *l.SideRemoved != sideRemoved {
		t.Fatalf("log line %+v (side removed %v) differs from the record %s %+v", l, l.SideRemoved, rec.Outcome, rec.Stats)
	}
}

// Replace mode: an identical file is left as it is and skipped as identical,
// a changed one is replaced, a missing one restored; the log agrees.
func TestReplaceSkipsIdenticalEndToEnd(t *testing.T) {
	r := newRestoreRig(t, "restore_ok")
	const id = "01JB0000000000000000000A01"
	r.fc.setRestore(id, restoreAnswer{sel: selection(id, api.DeviceRestoreOriginal, api.DeviceOverwriteIfChanged,
		"/C/d/same.txt", "/C/d/changed.txt", "/C/d/new.txt")})
	d := filepath.Join(r.drives["C"], "d")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	// The fake restic writes "restored:<line>" for each item.
	same := filepath.Join(d, "same.txt")
	if err := os.WriteFile(same, []byte("restored:/d/same.txt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(same+":Zone.Identifier", []byte("ZoneId=3"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "changed.txt"), []byte("edited since"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := start(t, r.o)
	r.fc.enqueue(restoreCommand(t, id))
	rec := r.waitClosed(t, id)
	run.stop()
	if rec.Outcome != restic.OutcomeSuccess || rec.Stats.FilesRestored != 2 || rec.Stats.FilesSkipped != 1 ||
		rec.Stats.FilesSkippedBy == nil || *rec.Stats.FilesSkippedBy != (api.RestoreSkips{Identical: 1}) {
		t.Fatalf("record = %s / %+v (split %+v)", rec.Outcome, rec.Stats, rec.Stats.FilesSkippedBy)
	}
	if readOr(same+":Zone.Identifier") != "ZoneId=3" {
		t.Fatal("the identical file lost its alternate data stream: it was replaced")
	}
	if readOr(filepath.Join(d, "changed.txt")) != "restored:/d/changed.txt" || readOr(filepath.Join(d, "new.txt")) != "restored:/d/new.txt" {
		t.Fatal("the changed or missing file was not restored")
	}
	sameAsRecord(t, r.finished(t, id), rec, false)
	r.noStagingLeft(t, id)
}

// Side folder with a junction and a selected folder: the folder is not
// counted, the junction is counted as a link (never "already there"); the log
// agrees.
func TestSideFolderCountsFilesAndLinks(t *testing.T) {
	r := newRestoreRig(t, "restore_link")
	outside := filepath.Join(r.base, "outside")
	_ = os.MkdirAll(outside, 0o755)
	t.Setenv(fakerestic.LinkTarget, outside)
	const id = "01JB0000000000000000000A02"
	r.fc.setRestore(id, restoreAnswer{sel: selection(id, api.DeviceRestoreSide, api.DeviceOverwriteNever, "/C/Users/x/Pics")})
	run := start(t, r.o)
	r.fc.enqueue(restoreCommand(t, id))
	rec := r.waitClosed(t, id)
	run.stop()
	// Pics\inner.txt restored; the folder Pics not counted; the junction a link.
	if rec.Outcome != restic.OutcomeSuccess || rec.Stats.FilesRestored != 1 || rec.Stats.FilesSkipped != 1 ||
		rec.Stats.FilesSkippedBy == nil || *rec.Stats.FilesSkippedBy != (api.RestoreSkips{Link: 1}) {
		t.Fatalf("record = %s / %+v (split %+v)", rec.Outcome, rec.Stats, rec.Stats.FilesSkippedBy)
	}
	sameAsRecord(t, r.finished(t, id), rec, false)
}

// A side restore that fails after restic wrote removes its folder: the record
// carries zero counts and no split, and the log line says the same numbers
// and that the folder was removed (Decision 7).
func TestSideRemovedLogMatchesRecord(t *testing.T) {
	r := newRestoreRig(t, "restore_ok")
	t.Setenv(fakerestic.FailFor, "D")
	const id = "01JB0000000000000000000A03"
	r.fc.setRestore(id, restoreAnswer{sel: selection(id, api.DeviceRestoreSide, api.DeviceOverwriteNever, "/C/a.txt", "/D/b.txt")})
	run := start(t, r.o)
	r.fc.enqueue(restoreCommand(t, id))
	rec := r.waitClosed(t, id)
	run.stop()
	if rec.Outcome != restic.OutcomeFailed || rec.Stats.FilesRestored != 0 || rec.Stats.FilesSkipped != 0 || rec.Stats.FilesSkippedBy != nil {
		t.Fatalf("record = %s / %+v", rec.Outcome, rec.Stats)
	}
	sameAsRecord(t, r.finished(t, id), rec, true)
}
