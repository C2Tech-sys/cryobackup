//go:build windows

package restoreplace

import (
	"path/filepath"
	"testing"
)

// Operator ruling A on ADR 0035 (2026-12-09): the walks count the real folders
// restic made (Counts.Folders, evidence only), parents of selected paths
// included; a junction is a link, never a folder; nothing is a result count.

func TestPlaceCountsFoldersAsEvidence(t *testing.T) {
	for _, mode := range []Mode{Keep, Replace} {
		r := newRig(t)
		mkdirs(t, filepath.Join(r.stage, "d", "Empty"))
		mkdirs(t, filepath.Join(r.stage, "e", "Also"))
		mkdirs(t, filepath.Join(r.dest, "e", "Also")) // already there: placed through, not made
		c, err := Place(r.stage, r.dest, sel(`d\Empty`, `e\Also`), mode)
		if err != nil {
			t.Fatal(err)
		}
		if c.Folders != 4 || c.Restored != 0 || c.Skipped != 0 || c.ErrorTotal() != 0 {
			t.Fatalf("mode %v: counts = %+v, want 4 folders and nothing else", mode, c)
		}
		if !exists(filepath.Join(r.dest, "d", "Empty")) || !exists(filepath.Join(r.dest, "e", "Also")) {
			t.Fatalf("mode %v: an empty selected folder is not in place", mode)
		}
	}
}

func TestCountSideCountsFoldersAsEvidence(t *testing.T) {
	base := t.TempDir()
	top := filepath.Join(base, "C")
	mkdirs(t, filepath.Join(top, "Users", "bob", "Empty"))
	outside := filepath.Join(base, "outside")
	mkdirs(t, outside)
	junction(t, filepath.Join(top, "Users", "bob", "j"), outside)
	c, err := CountSide(top, sel(`Users\bob`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Folders != 3 || c.Restored != 0 || c.Skipped != 1 || c.SkippedLink != 1 || c.ErrorTotal() != 0 {
		t.Fatalf("side counts = %+v, want 3 folders (Users, bob, Empty) and 1 link", c)
	}
}

func TestMergeCarriesFolders(t *testing.T) {
	var c Counts
	c.Merge(Counts{Folders: 2})
	c.Merge(Counts{Folders: 3, Restored: 1})
	if c.Folders != 5 || c.Restored != 1 {
		t.Fatalf("merged = %+v", c)
	}
}
