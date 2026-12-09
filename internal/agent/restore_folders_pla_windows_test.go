//go:build windows

package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/agent/config"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// Operator ruling A on ADR 0035 (2026-12-09), end to end through the
// executor: a selection that held only empty folders succeeds with
// empty_folders and no file count, in keep, replace and side mode, and a side
// restore keeps its folder; a selection whose files did not arrive still
// fails; an older console (no accepts_empty_folders) sees today's FAILED; a
// mixed selection is unaffected.

// emptyFoldersLogged is the empty_folders and side_folder_removed of the
// "restore finished" line of restore id.
func (r *restoreRig) emptyFoldersLogged(t *testing.T, id string) (int64, bool) {
	t.Helper()
	for _, l := range strings.Split(readFile(t, config.Layout{Root: r.dir}.AgentLog()), "\n") {
		if !strings.Contains(l, `"msg":"restore finished"`) || !strings.Contains(l, `"restore":"`+id+`"`) {
			continue
		}
		var f struct {
			EmptyFolders int64 `json:"empty_folders"`
			SideRemoved  bool  `json:"side_folder_removed"`
		}
		if err := json.Unmarshal([]byte(l), &f); err != nil {
			t.Fatalf("the restore finished line does not parse: %v", err)
		}
		return f.EmptyFolders, f.SideRemoved
	}
	t.Fatalf("no restore finished line for %s", id)
	return 0, false
}

func TestEmptyFoldersOnlySucceeds(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   string
		mode api.DeviceRestoreMode
		ow   api.DeviceRestoreOverwrite
	}{
		{"keep", "01JB0000000000000000000B01", api.DeviceRestoreOriginal, api.DeviceOverwriteNever},
		{"replace", "01JB0000000000000000000B02", api.DeviceRestoreOriginal, api.DeviceOverwriteIfChanged},
		{"side", "01JB0000000000000000000B03", api.DeviceRestoreSide, api.DeviceOverwriteNever},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRestoreRig(t, "restore_empty_dirs")
			sel := selection(tc.id, tc.mode, tc.ow, "/C/d/Empty", "/C/e/Also")
			sel.AcceptsEmptyFolders = true
			r.fc.setRestore(tc.id, restoreAnswer{sel: sel})
			run := start(t, r.o)
			r.fc.enqueue(restoreCommand(t, tc.id))
			rec := r.waitClosed(t, tc.id)
			run.stop()
			// d, d\Empty, e, e\Also: four folders restic made and the walk found.
			if rec.Outcome != restic.OutcomeSuccess || rec.Stats.EmptyFolders != 4 || rec.Stats.FilesRestored != 0 ||
				rec.Stats.FilesSkipped != 0 || rec.Stats.RestoreResult != "" || rec.Stats.FilesSkippedBy != nil {
				t.Fatalf("record = %s / %+v", rec.Outcome, rec.Stats)
			}
			where := r.drives["C"]
			if tc.mode == api.DeviceRestoreSide {
				where = filepath.Join(r.sideFolder(tc.id), "C")
			}
			for _, d := range []string{filepath.Join(where, "d", "Empty"), filepath.Join(where, "e", "Also")} {
				if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
					t.Fatalf("a selected empty folder is not in place (side folder kept?): %v", err)
				}
			}
			if n, removed := r.emptyFoldersLogged(t, tc.id); n != 4 || removed {
				t.Fatalf("log line: empty_folders %d, side_folder_removed %v; want 4, false", n, removed)
			}
			if tc.mode != api.DeviceRestoreSide {
				r.noStagingLeft(t, tc.id)
			}
		})
	}
}

// A console that did not say it accepts a folders-only success (an older
// console) gets today's FAILED/other: it would refuse the record otherwise.
func TestEmptyFoldersOnlyOlderConsoleFails(t *testing.T) {
	r := newRestoreRig(t, "restore_empty_dirs")
	const id = "01JB0000000000000000000B04"
	r.fc.setRestore(id, restoreAnswer{sel: selection(id, api.DeviceRestoreSide, api.DeviceOverwriteNever, "/C/d/Empty")})
	run := start(t, r.o)
	r.fc.enqueue(restoreCommand(t, id))
	rec := r.waitClosed(t, id)
	run.stop()
	if rec.Outcome != restic.OutcomeFailed || rec.Stats.RestoreResult != api.RestoreResultOther || rec.Stats.EmptyFolders != 0 {
		t.Fatalf("record = %s / %+v", rec.Outcome, rec.Stats)
	}
	if _, err := os.Lstat(r.sideFolder(id)); err == nil {
		t.Fatal("the side folder of a failed restore was kept")
	}
}

// A selection that held files of which none arrived (restic 0.19.1 counted
// them in files_restored, the walk found only the folders above them) fails
// exactly as before: never a quiet green. The verifier's case is one zero-byte
// file under one parent, where total_files (1) does not exceed the folders
// found (1) and only files_restored (2) tells them apart.
func TestFilesThatDidNotArriveStillFail(t *testing.T) {
	for _, tc := range []struct {
		name  string
		id    string
		mode  api.DeviceRestoreMode
		paths []string
	}{
		{"one parent, one zero-byte file (verifier)", "01JB0000000000000000000B05", api.DeviceRestoreOriginal, []string{"/C/d/a.txt"}},
		{"one parent, one zero-byte file, side", "01JB0000000000000000000B06", api.DeviceRestoreSide, []string{"/C/d/a.txt"}},
		{"several parents, one zero-byte file", "01JB0000000000000000000B08", api.DeviceRestoreOriginal, []string{"/C/x/y/z/a.txt"}},
		{"several parents, one zero-byte file, side", "01JB0000000000000000000B09", api.DeviceRestoreSide, []string{"/C/x/y/z/a.txt"}},
		{"two files under one parent", "01JB0000000000000000000B0A", api.DeviceRestoreOriginal, []string{"/C/d/a.txt", "/C/d/b.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRestoreRig(t, "restore_files_vanish")
			sel := selection(tc.id, tc.mode, api.DeviceOverwriteNever, tc.paths...)
			sel.AcceptsEmptyFolders = true
			r.fc.setRestore(tc.id, restoreAnswer{sel: sel})
			run := start(t, r.o)
			r.fc.enqueue(restoreCommand(t, tc.id))
			rec := r.waitClosed(t, tc.id)
			run.stop()
			if rec.Outcome != restic.OutcomeFailed || rec.Stats.RestoreResult != api.RestoreResultOther || rec.Stats.EmptyFolders != 0 {
				t.Fatalf("record = %s / %+v", rec.Outcome, rec.Stats)
			}
			if tc.mode == api.DeviceRestoreSide {
				if _, err := os.Lstat(r.sideFolder(tc.id)); err == nil {
					t.Fatal("the side folder of a failed restore was kept")
				}
			}
		})
	}
}

// A selection with a file and a folder holding a file is counted as before,
// with no empty_folders.
func TestMixedSelectionUnaffected(t *testing.T) {
	r := newRestoreRig(t, "restore_ok")
	const id = "01JB0000000000000000000B07"
	sel := selection(id, api.DeviceRestoreOriginal, api.DeviceOverwriteNever, "/C/d/a.txt", "/C/Pics")
	sel.AcceptsEmptyFolders = true
	r.fc.setRestore(id, restoreAnswer{sel: sel})
	run := start(t, r.o)
	r.fc.enqueue(restoreCommand(t, id))
	rec := r.waitClosed(t, id)
	run.stop()
	if rec.Outcome != restic.OutcomeSuccess || rec.Stats.FilesRestored != 2 || rec.Stats.FilesSkipped != 0 || rec.Stats.EmptyFolders != 0 {
		t.Fatalf("record = %s / %+v", rec.Outcome, rec.Stats)
	}
	if n, _ := r.emptyFoldersLogged(t, id); n != 0 {
		t.Fatalf("log line empty_folders = %d, want 0", n)
	}
}
