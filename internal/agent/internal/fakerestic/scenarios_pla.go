package fakerestic

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Folder scenarios of ticket PL-A (operator ruling A on ADR 0035, 2026-12-09):
// restic 0.19.1 counts every folder it makes below the target as an item of
// total_files and files_restored (parents of a selected path included, the
// target itself not), and a folder has no bytes.
//
//   - "restore_empty_dirs": every include-file line is an empty folder; the
//     fake makes the folders only and reports them as restic does.
//   - "restore_files_vanish": every line is a file, but the fake makes only
//     the folders above them and still reports the files as items (with no
//     bytes): a selection that held files of which none arrived.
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
	n := len(dirs) + files
	fmt.Printf(`{"message_type":"summary","total_files":%d,"files_restored":%d,"total_bytes":0,"bytes_restored":0}`+"\n", n, n)
	return 0, true
}
