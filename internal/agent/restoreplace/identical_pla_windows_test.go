//go:build windows

package restoreplace

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// ADR 0035 (ticket PL-A): replace mode leaves a file whose content equals the
// snapshot's exactly as it is and counts it as skipped (identical); the
// counts mean files in every mode; links are counted as links. Non-elevated,
// like the rest of this package's tests.

// fileState is everything ADR 0035 Decision 1 says an identical file keeps.
type fileState struct {
	content []byte
	sddl    string // owner and DACL
	attrs   uint32
	created windows.Filetime
	written windows.Filetime
	id      [3]uint32 // volume serial, file index: a replace would bring the staged file's id
	ads     string
}

func stateOf(t *testing.T, p string) fileState {
	t.Helper()
	var s fileState
	var err error
	if s.content, err = os.ReadFile(p); err != nil {
		t.Fatal(err)
	}
	sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	s.sddl = sd.String()
	h, err := openNoFollow(p, windows.FILE_READ_ATTRIBUTES, shareAll)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	fi, err := fileInfo(h)
	if err != nil {
		t.Fatal(err)
	}
	s.attrs, s.created, s.written = fi.FileAttributes, fi.CreationTime, fi.LastWriteTime
	s.id = [3]uint32{fi.VolumeSerialNumber, fi.FileIndexHigh, fi.FileIndexLow}
	if b, err := os.ReadFile(p + ":Zone.Identifier"); err == nil {
		s.ads = string(b)
	}
	return s
}

func (a fileState) equal(b fileState) bool {
	return bytes.Equal(a.content, b.content) && a.sddl == b.sddl && a.attrs == b.attrs && a.created == b.created &&
		a.written == b.written && a.id == b.id && a.ads == b.ads
}

// TestReplaceLeavesIdenticalUntouched: an identical file keeps its content,
// owner, DACL, attributes, alternate data stream, timestamps and file id, and
// is counted as skipped (identical); a changed file (same size, one byte
// different, and one across several compare chunks) is replaced; a file whose
// DACL differs but whose content does not is identical (Decision 3).
func TestReplaceLeavesIdenticalUntouched(t *testing.T) {
	r := newRig(t)
	user := me(t)
	big := bytes.Repeat([]byte("0123456789abcdef"), (3*compareChunk+123)/16)
	bigChanged := append([]byte(nil), big...)
	bigChanged[len(bigChanged)-1] ^= 1

	// Identical, with its own DACL, an ADS and an old write time.
	same := filepath.Join(r.dest, "d", "same.txt")
	write(t, same, "the snapshot's content")
	setSDDL(t, same, "D:P(A;;FA;;;"+user+")(A;;FA;;;SY)(A;;FR;;;BG)")
	if err := os.WriteFile(same+":Zone.Identifier", []byte("[ZoneTransfer]\r\nZoneId=3\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(same, old, old); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(r.stage, "d", "same.txt"), "the snapshot's content")

	// Identical content, only the DACL differs from the staged copy's.
	daclOnly := filepath.Join(r.dest, "d", "dacl-only.txt")
	write(t, daclOnly, "same bytes")
	setSDDL(t, daclOnly, "D:P(A;;FA;;;"+user+")(A;;FR;;;WD)")
	write(t, filepath.Join(r.stage, "d", "dacl-only.txt"), "same bytes")

	// Identical across several compare chunks.
	bigSame := filepath.Join(r.dest, "d", "big-same.bin")
	write(t, bigSame, string(big))
	write(t, filepath.Join(r.stage, "d", "big-same.bin"), string(big))

	// Changed: same size, one byte different; and a different size; and a
	// large file whose last byte differs.
	write(t, filepath.Join(r.dest, "d", "changed.txt"), "abcd")
	write(t, filepath.Join(r.stage, "d", "changed.txt"), "abce")
	write(t, filepath.Join(r.dest, "d", "longer.txt"), "old")
	write(t, filepath.Join(r.stage, "d", "longer.txt"), "restored")
	write(t, filepath.Join(r.dest, "d", "big-changed.bin"), string(big))
	write(t, filepath.Join(r.stage, "d", "big-changed.bin"), string(bigChanged))

	before := map[string]fileState{"same": stateOf(t, same), "dacl": stateOf(t, daclOnly), "big": stateOf(t, bigSame)}

	c, err := Place(r.stage, r.dest, sel(`d`), Replace)
	if err != nil {
		t.Fatal(err)
	}
	if c.Restored != 3 || c.Skipped != 3 || c.SkippedIdentical != 3 || c.SkippedExists != 0 || c.SkippedLink != 0 || c.ErrorTotal() != 0 {
		t.Fatalf("counts = %+v, want 3 restored and 3 skipped as identical", c)
	}
	wantSkipBytes := uint64(len("the snapshot's content") + len("same bytes") + len(big))
	if c.BytesSkipped != wantSkipBytes || c.BytesRestored != uint64(len("abce")+len("restored")+len(big)) {
		t.Fatalf("bytes = %d restored / %d skipped", c.BytesRestored, c.BytesSkipped)
	}
	for name, p := range map[string]string{"same": same, "dacl": daclOnly, "big": bigSame} {
		if after := stateOf(t, p); !after.equal(before[name]) {
			t.Errorf("%s was touched:\n before %+v\n after  %+v", name, before[name], after)
		}
	}
	if before["same"].ads == "" {
		t.Fatal("the test's alternate data stream was not written")
	}
	if read(t, filepath.Join(r.dest, "d", "changed.txt")) != "abce" || read(t, filepath.Join(r.dest, "d", "longer.txt")) != "restored" {
		t.Fatal("a changed file was not replaced")
	}
	if b, _ := os.ReadFile(filepath.Join(r.dest, "d", "big-changed.bin")); !bytes.Equal(b, bigChanged) {
		t.Fatal("the large changed file was not replaced")
	}
	// The identical files' staged copies stay in staging for the clean-up walk.
	if !exists(filepath.Join(r.stage, "d", "same.txt")) {
		t.Fatal("the staged copy of an identical file was moved")
	}
}

// TestKeepModeIdenticalIsExists: keep mode does not compare (Decision 1: keep
// and side modes do not change); an existing file is skipped as exists.
func TestKeepModeIdenticalIsExists(t *testing.T) {
	r := newRig(t)
	write(t, filepath.Join(r.dest, "d", "f.txt"), "same")
	write(t, filepath.Join(r.stage, "d", "f.txt"), "same")
	c, err := Place(r.stage, r.dest, sel(`d`), Keep)
	if err != nil {
		t.Fatal(err)
	}
	if c.Skipped != 1 || c.SkippedExists != 1 || c.SkippedIdentical != 0 || c.Restored != 0 {
		t.Fatalf("counts = %+v", c)
	}
}

// TestReplaceLockedIdenticalIsTargetLocked: a destination another program
// holds open goes down today's path (target_locked) even when its content is
// identical, and is left as it is.
func TestReplaceLockedIdenticalIsTargetLocked(t *testing.T) {
	r := newRig(t)
	d := filepath.Join(r.dest, "d", "locked.txt")
	write(t, d, "same")
	write(t, filepath.Join(r.stage, "d", "locked.txt"), "same")
	p, _ := windows.UTF16PtrFromString(d)
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	c, err := Place(r.stage, r.dest, sel(`d`), Replace)
	if err != nil {
		t.Fatal(err)
	}
	if c.Errors[ClassTargetLocked] != 1 || c.Restored != 0 || c.Skipped != 0 {
		t.Fatalf("counts = %+v, want 1 target_locked", c)
	}
}

// TestReplaceUnreadableIdenticalIsReplaced (Decision 4): a destination the
// agent may delete but not read cannot be compared, so it is replaced exactly
// as before and counted restored; it is never reported identical unread.
func TestReplaceUnreadableIdenticalIsReplaced(t *testing.T) {
	r := newRig(t)
	user := me(t)
	d := filepath.Join(r.dest, "d", "noread.txt")
	write(t, d, "same")
	// DELETE, READ_CONTROL, WRITE_DAC, WRITE_OWNER, SYNCHRONIZE and the
	// attribute rights: everything placement needs except reading the data.
	setSDDL(t, d, "D:P(A;;0x1F0180;;;"+user+")")
	write(t, filepath.Join(r.stage, "d", "noread.txt"), "same")
	staged := idOf(t, filepath.Join(r.stage, "d", "noread.txt"))
	c, err := Place(r.stage, r.dest, sel(`d`), Replace)
	if err != nil {
		t.Fatal(err)
	}
	if c.Restored != 1 || c.Skipped != 0 || c.ErrorTotal() != 0 {
		t.Fatalf("counts = %+v, want 1 restored (no comparison possible)", c)
	}
	if idOf(t, d) != staged {
		t.Fatal("the destination is not the staged file: it was not replaced")
	}
}

// idOf is the file id (volume serial, file index) of p, read through a handle
// that asks for attributes only.
func idOf(t *testing.T, p string) [3]uint32 {
	t.Helper()
	h, err := openNoFollow(p, windows.FILE_READ_ATTRIBUTES, shareAll)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	fi, err := fileInfo(h)
	if err != nil {
		t.Fatal(err)
	}
	return [3]uint32{fi.VolumeSerialNumber, fi.FileIndexHigh, fi.FileIndexLow}
}

// TestSameContentNeverTrustsAWriter: a destination another program has open
// for writing cannot be opened shared-for-reading-only, so the comparison is
// not made (false), whatever the bytes.
func TestSameContentNeverTrustsAWriter(t *testing.T) {
	r := newRig(t)
	d := filepath.Join(r.dest, "f.txt")
	write(t, d, "same")
	write(t, filepath.Join(r.stage, "f.txt"), "same")
	p, _ := windows.UTF16PtrFromString(d)
	wh, err := windows.CreateFile(p, windows.GENERIC_WRITE, shareAll, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(wh)
	sh, err := openNoFollow(r.stage, holdAccess, shareRW)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(sh)
	dh, err := openNoFollow(r.dest, holdAccess, shareRW)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(dh)
	dPath, _ := finalPath(dh)
	fh, err := openStagedFileAt(sh, "f.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(fh)
	if sameContent(sh, fh, "f.txt", 4, dh, dPath) {
		t.Fatal("compared a destination another program can write")
	}
	windows.CloseHandle(wh)
	if !sameContent(sh, fh, "f.txt", 4, dh, dPath) {
		t.Fatal("identical files are not reported identical once the writer is gone")
	}
	if sameContent(sh, fh, "f.txt", 5, dh, dPath) {
		t.Fatal("a size other than the staged file's was reported identical")
	}
}

// TestPlaceCountsFilesNotFolders (Decision 5): neither a selected folder the
// agent creates nor one that exists is counted. A junction restic restored is
// deleted by RemoveReparsePoints before placement, which returns it for the
// caller to count as a link (restore.go).
func TestPlaceCountsFilesNotFolders(t *testing.T) {
	r := newRig(t)
	write(t, filepath.Join(r.stage, "made", "a.txt"), "a")
	mkdirs(t, filepath.Join(r.stage, "empty"))
	write(t, filepath.Join(r.stage, "there", "b.txt"), "b")
	mkdirs(t, filepath.Join(r.dest, "there"))
	outside := filepath.Join(r.base, "outside")
	mkdirs(t, outside)
	junction(t, filepath.Join(r.stage, "there", "link"), outside)
	links, err := RemoveReparsePoints(r.stage)
	if err != nil || links != 1 {
		t.Fatalf("RemoveReparsePoints = %d, %v", links, err)
	}
	c, err := Place(r.stage, r.dest, sel(`made`, `empty`, `there`), Keep)
	if err != nil {
		t.Fatal(err)
	}
	if c.Restored != 2 || c.Skipped != 0 || c.ErrorTotal() != 0 {
		t.Fatalf("counts = %+v, want 2 restored files and no folder", c)
	}
	if !exists(filepath.Join(r.dest, "empty")) {
		t.Fatal("the empty selected folder was not made")
	}
}

// TestCountSideCountsFilesAndLinks (Decisions 5 and 6): in the side folder a
// selected folder is not counted and a junction is a link, never "already
// there".
func TestCountSideCountsFilesAndLinks(t *testing.T) {
	base := t.TempDir()
	top := filepath.Join(base, "C")
	write(t, filepath.Join(top, "Users", "bob", "doc.txt"), "doc")
	write(t, filepath.Join(top, "Users", "bob", "sub", "n.txt"), "nn")
	outside := filepath.Join(base, "outside")
	mkdirs(t, outside)
	junction(t, filepath.Join(top, "Users", "bob", "j"), outside)
	c, err := CountSide(top, sel(`Users\bob`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Restored != 2 || c.BytesRestored != 5 || c.Skipped != 1 || c.SkippedLink != 1 || c.SkippedExists != 0 || c.ErrorTotal() != 0 {
		t.Fatalf("side counts = %+v, want 2 files and 1 link", c)
	}
}
