package fakerestic

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Folder scenarios of ticket PL-A (operator ruling A on ADR 0035, 2026-12-09),
// with the counts restic 0.19.1 prints, as measured by the PL-A verifier with
// the real binary (and recorded in p22-spike.md, 14 vs 16):
//
//   - files_restored counts every folder restic makes below the target, the
//     parents of the selected paths included, and every file: two empty
//     folders /d/Empty and /e/Also print files_restored 4; one zero-byte file
//     /z/y/zero.txt prints 3;
//   - total_files counts the selected items (and what is below them) but not
//     the unselected parents: 2 and 1 for the same two selections;
//   - a folder or a zero-byte file has no bytes.
//
// "restore_empty_dirs": every include-file line is an empty folder; the fake
// makes the folders only. "restore_files_vanish": every line is a zero-byte
// file, but the fake makes only the folders above them and still reports the
// files as restic would: a selection that held files of which none arrived.
func folderScenario(scenario, target string, lines []string, dry bool) (int, bool) {
	switch scenario {
	case "restore_empty_dirs", "restore_files_vanish":
	default:
		return 0, false
	}
	dirs := map[string]bool{}
	files := 0
	for _, l := range lines {
		parts := strings.Split(strings.Trim(l, "/"), "/")
		if scenario == "restore_files_vanish" {
			parts, files = parts[:len(parts)-1], files+1
		}
		for i := range parts {
			dirs[filepath.Join(append([]string{target}, parts[:i+1]...)...)] = true
		}
	}
	if !dry {
		for d := range dirs {
			_ = os.MkdirAll(d, 0o755)
		}
	}
	total, restored := len(lines), len(dirs)+files
	fmt.Printf(`{"message_type":"summary","total_files":%d,"files_restored":%d,"total_bytes":0,"bytes_restored":0}`+"\n", total, restored)
	return 0, true
}
