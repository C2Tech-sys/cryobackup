//go:build windows

package restoreplace

import (
	"bytes"
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

var errNotRealDir = errors.New("restoreplace: not a real folder")

// testHookBeforeMove, when a test sets it, runs between the destination
// checks and the parent re-read of each file move, with the destination path:
// the window a race would use.
var testHookBeforeMove func(dest string)

// testHookPostMove, when a test sets it, replaces the placed file's final path
// read after the move (to drive the alarm branch).
var testHookPostMove func(got string) string

// testHookBeforeFileOpen, when a test sets it, runs just before a staged file
// is opened (with its staged full path): the window for swapping something
// else in at the name.
var testHookBeforeFileOpen func(staged string)

// testHookBeforeFix, when a test sets it, runs after a file was moved and
// passed the final-path check, just before its descriptor is rewritten (with
// its full destination path): the window for adding a hard link.
var testHookBeforeFix func(dest string)

// Place moves the files restic restored into staging to their original
// location under driveRoot (ADR 0027, "Original location: restore into
// staging, then place", step 4). staging is the restore's fresh staging folder
// (<L>:\.cryobackup-restore\<restore id>), whose tree mirrors the drive below
// the drive root; driveRoot is "<L>:\"; sel are the selected paths below the
// drive root. Reparse points must already have been removed from staging
// (RemoveReparsePoints); one met here is skipped and left for the clean-up
// walk.
//
// Only staging and the drive root are opened by path. Every component below
// them, in staging and at the destination, is opened or created relative to
// its held parent handle (ntAt: NtCreateFile with RootDirectory and the single
// name, FILE_OPEN_REPARSE_POINT), never by a full path, so a component cannot
// be resolved through a junction, whatever happens to the path meanwhile (fix
// batch 2, H1; ADR 0027 "No placement step reopens a file or folder by name").
//
// The rules, each where it is applied:
//
//   - the destination is checked from the drive root down, every component
//     opened by the agent itself without following it, its tag read through
//     the handle: a name surrogate anywhere refuses the items below it
//     (guard_refused), a reparse tag that is not a name surrogate is an
//     ordinary folder (openDestDir);
//   - every checked folder is held, with a data right and without
//     FILE_SHARE_DELETE, until the items below it are placed (the recursion
//     keeps the handle of every ancestor open);
//   - a folder that does not exist is created by the agent relative to its
//     held parent and inherits from it, in the same call that opens and holds
//     it; a folder that exists is never changed (openDestDir);
//   - names are compared exactly and the chain is confirmed: each component's
//     final path, read through its handle, must equal its parent's final path
//     plus the expected name (chainOK), which also refuses an 8.3 match;
//   - one handle per placed file: opened once, as a non-directory, shared for
//     reading only, renamed through it relative to the held parent with
//     FileRenameInfoEx, descriptor applied through it (placeFile); a staged
//     entry that is a folder, a reparse point or a file with more than one
//     link is refused (guard_refused), and the link count is read again
//     through the handle just before the descriptor rewrite (P22-D2);
//   - immediately before each move the parent's tag and final path are read
//     again through its held handle (placeFile), and after the move the
//     file's final path is checked against the intended one (the ADR's
//     fallback, counted under guard_refused if it ever differs);
//   - a file that does not exist is moved in with a no-replace rename; a lost
//     race is skipped and counted, never overwritten (foreman ruling,
//     2026-11-25: counted in files_skipped);
//   - an existing file is skipped in keep mode; in replace mode only a checked
//     regular file is replaced, a read-only or system one is access_denied,
//     and one whose content equals the staged file's, byte for byte, is left
//     untouched and skipped as identical (ADR 0035; sameContent);
//   - a file where a folder is, or a folder where a file is, is guard_refused
//     in any mode;
//   - the descriptor of a moved file: unless the snapshot's DACL is
//     protected, its explicit entries are applied again with
//     UNPROTECTED_DACL_SECURITY_INFORMATION through the file's handle
//     (fixDescriptor).
//
// The returned error is a failure of the walk itself (staging or the drive
// root could not be read); everything per item is in Counts.
func Place(staging, driveRoot string, sel []Rel, mode Mode) (Counts, error) {
	var c Counts
	sh, err := openNoFollow(staging, holdAccess, shareRW)
	if err != nil {
		return c, err
	}
	defer windows.CloseHandle(sh)
	if ti, err := tagOf(sh); err != nil || ti.reparse() || !ti.dir() {
		return c, errNotRealDir
	}
	dh, err := openNoFollow(driveRoot, holdAccess, shareRW)
	if err != nil {
		return c, err
	}
	defer windows.CloseHandle(dh)
	if ti, err := tagOf(dh); err != nil || ti.surrogate() || !ti.dir() {
		return c, errNotRealDir
	}
	rootPath, err := finalPath(dh)
	if err != nil {
		return c, err
	}
	p := &placer{sel: sel, mode: mode, c: &c}
	if len(driveRoot) >= 2 && driveRoot[1] == ':' {
		p.vol = driveRoot[:2]
	}
	return c, p.dir(sh, dh, rootPath, nil)
}

type placer struct {
	sel  []Rel
	mode Mode
	c    *Counts
	vol  string // "C:", for the test hook's path only
}

// dir places the entries of one staged folder (held as sh) into the
// destination folder held as dh, whose final path is dPath. rel is the
// folder's path below the drive root.
func (p *placer) dir(sh, dh windows.Handle, dPath string, rel []string) error {
	ents, err := listDir(sh)
	if err != nil {
		return err
	}
	for _, e := range ents {
		childRel := append(append([]string(nil), rel...), e.name)
		r, _ := relate(childRel, p.sel)
		if r == relNone {
			// restic restored something no selected path explains: the agent
			// writes only at the original location of a selected item.
			p.c.Add(ClassGuardRefused, countItemsAt(sh, e.name))
			continue
		}
		if e.attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0 && e.attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
			if err := p.subdir(sh, dh, dPath, e.name, childRel); err != nil {
				return err
			}
			continue
		}
		if r != relUnder {
			// A file above every selected path cannot be a selected item.
			p.c.Add(ClassGuardRefused, 1)
			continue
		}
		p.placeFile(sh, e.name, dh, dPath)
	}
	return nil
}

// subdir handles one staged folder: open (or create) and hold its destination
// counterpart relative to dh, then recurse.
func (p *placer) subdir(sParent, dh windows.Handle, dPath, name string, rel []string) error {
	sh, err := openAt(sParent, name, holdAccess, shareRW)
	if err != nil {
		p.c.Add(ClassOther, countItemsAt(sParent, name))
		return nil
	}
	defer windows.CloseHandle(sh)
	if ti, err := tagOf(sh); err != nil || ti.reparse() || !ti.dir() {
		p.c.Skip(SkipLink, 1, 0) // a link restic made: left for the clean-up walk
		return nil
	}
	p.c.Folders++ // evidence only, never a result count (Counts.Folders)
	ch, chPath, _, cls := openDestDir(dh, dPath, name)
	if cls != "" {
		p.c.Add(cls, countItemsAt(sParent, name))
		return nil
	}
	defer windows.CloseHandle(ch)
	// A folder is never counted as restored or skipped, selected or not, made
	// by the agent or already there (ADR 0035, Decision 5): it is how files get
	// placed, not a result. Counts.Folders above is evidence, not a count.
	return p.dir(sh, ch, chPath, rel)
}

// openDestDir opens the destination folder name relative to its held parent
// dh (final path dPath), without following it, and holds it; it creates it
// first, in the same call, when it does not exist. It returns the folder's
// final path, or a class when the items below must not be placed.
func openDestDir(dh windows.Handle, dPath, name string) (h windows.Handle, path string, created bool, cls Class) {
	if ti, err := tagOf(dh); err != nil || ti.surrogate() {
		return windows.InvalidHandle, "", false, ClassGuardRefused
	}
	h, err := openAt(dh, name, holdAccess, shareRW)
	if notFound(err) {
		// No security descriptor: the new folder inherits from its parent
		// (ADR 0027: recreated folders get their parent's permissions). If
		// something appeared at the name meanwhile, creation fails and the
		// existing item is checked like any other.
		h, err = createDirAt(dh, name, holdAccess, shareRW)
		if err == nil {
			created = true
		} else if existsErr(err) {
			h, err = openAt(dh, name, holdAccess, shareRW)
		}
	}
	if err != nil {
		return windows.InvalidHandle, "", false, classify(err)
	}
	ti, err := tagOf(h)
	switch {
	case err != nil:
		cls = ClassOther
	case ti.surrogate():
		cls = ClassGuardRefused // a junction, a symbolic link or a mount point on the path
	case !ti.dir():
		cls = ClassGuardRefused // a file where a folder is
	case !chainOK(h, dPath, name):
		cls = ClassGuardRefused // an 8.3 or otherwise inexact match, or a broken chain
	}
	if cls != "" {
		_ = windows.CloseHandle(h)
		return windows.InvalidHandle, "", false, cls
	}
	return h, dPath + pathSep(dPath) + name, created, ""
}

// pathSep is the separator to put between a final path and a name ("" after
// the volume root "\").
func pathSep(p string) string {
	if len(p) > 0 && p[len(p)-1] == '\\' {
		return ""
	}
	return `\`
}

// stagedAccess is how a staged file is opened, once: DELETE to rename it,
// READ_CONTROL and WRITE_DAC for its descriptor.
const stagedAccess = windows.DELETE | windows.SYNCHRONIZE | windows.FILE_READ_ATTRIBUTES | windows.READ_CONTROL | windows.WRITE_DAC

// placeFile places the staged file name (in the staged folder held as sh) at
// the same name inside the destination folder held as dh (final path dPath).
func (p *placer) placeFile(sh windows.Handle, name string, dh windows.Handle, dPath string) {
	if testHookBeforeFileOpen != nil {
		if sp, err := finalPath(sh); err == nil {
			testHookBeforeFileOpen(p.vol + sp + pathSep(sp) + name)
		}
	}
	// The staged file is opened once, relative to its held staged folder, as
	// a non-directory (FILE_NON_DIRECTORY_FILE: the type is enforced in the
	// open itself, P22-D2 S2) and shared for reading only: no other process
	// may write it, or rename or delete it (no FILE_SHARE_WRITE, no
	// FILE_SHARE_DELETE), from this open to the rename (S3).
	fh, err := openStagedFileAt(sh, name)
	if err != nil {
		if stagedNotRegular(sh, name) {
			p.c.Add(ClassGuardRefused, 1) // a folder or a reparse point at a file's name
			return
		}
		p.c.Add(ClassOther, 1)
		return
	}
	defer windows.CloseHandle(fh)
	ti, err := tagOf(fh)
	if err != nil {
		p.c.Add(ClassOther, 1)
		return
	}
	if ti.reparse() || ti.dir() {
		// RemoveReparsePoints ran before placement, so a link here was put
		// there since: never moved into place (S2).
		p.c.Add(ClassGuardRefused, 1)
		return
	}
	fi, err := fileInfo(fh)
	if err != nil {
		p.c.Add(ClassOther, 1)
		return
	}
	if fi.NumberOfLinks > 1 {
		// A staged file with another name: its descriptor is the other
		// name's too, which may be outside staging. Never renamed into place,
		// never given fixDescriptor; the clean-up walk unlinks it (S1).
		p.c.Add(ClassGuardRefused, 1)
		return
	}
	size := sizeOf(fi)
	want := dPath + pathSep(dPath) + name

	// What is at the destination name now, looked up in the held parent.
	replace := false
	if xh, err := openAt(dh, name, windows.FILE_READ_ATTRIBUTES, shareAll); err == nil {
		xt, terr := tagOf(xh)
		okName := chainOK(xh, dPath, name)
		_ = windows.CloseHandle(xh)
		switch {
		case terr != nil:
			p.c.Add(ClassOther, 1)
			return
		case xt.surrogate(), xt.dir(), !okName:
			// A link, a folder where a file is, or an inexact name match.
			p.c.Add(ClassGuardRefused, 1)
			return
		case p.mode == Keep:
			p.c.Skip(SkipExists, 1, size)
			return
		case xt.Attrs&(windows.FILE_ATTRIBUTE_READONLY|windows.FILE_ATTRIBUTE_SYSTEM) != 0:
			// Checked by the agent, never cleared: Windows itself would
			// replace a system file (p22-spike.md:532-540).
			p.c.Add(ClassAccessDenied, 1)
			return
		}
		// A file another program holds open cannot be replaced; probing with
		// DELETE says so as a sharing violation (target_locked) rather than the
		// access denied the rename itself would report.
		lh, lerr := openAt(dh, name, windows.DELETE|windows.FILE_READ_ATTRIBUTES, shareAll)
		if lerr != nil {
			p.c.Add(classify(lerr), 1)
			return
		}
		_ = windows.CloseHandle(lh)
		// Every guard passed (ADR 0035, Decision 1): a destination whose
		// content equals the staged file's is left exactly as it is. When the
		// comparison cannot be made, the file is replaced as before (Decision
		// 4): sameContent reports identical only after comparing every byte.
		if sameContent(sh, fh, name, size, dh, dPath) {
			p.c.Skip(SkipIdentical, 1, size)
			return
		}
		replace = true // a checked regular file with no name-surrogate tag
	} else if !notFound(err) {
		p.c.Add(classify(err), 1)
		return
	}

	if testHookBeforeMove != nil {
		testHookBeforeMove(p.vol + want)
	}
	// The parent again, through its held handle, immediately before the move:
	// its tag (the hold is not credited with stopping a held folder from being
	// turned into a reparse point in place) and its final path (the chain).
	if pt, err := tagOf(dh); err != nil || pt.surrogate() {
		p.c.Add(ClassGuardRefused, 1)
		return
	}
	if got, err := finalPath(dh); err != nil || got != dPath {
		p.c.Add(ClassGuardRefused, 1)
		return
	}
	if err := renameRelative(fh, dh, name, replace); err != nil {
		if !replace && existsErr(err) {
			p.c.Skip(SkipExists, 1, size) // something appeared at the name: never overwritten
			return
		}
		p.c.Add(classify(err), 1)
		return
	}
	// The ADR's fallback check, kept as a second guard: the placed file's own
	// final path. A difference means the move did not land where intended;
	// it is counted as a refusal and its descriptor is left as staging gave
	// it (Administrators and SYSTEM only), so nothing is opened up.
	got, err := finalPath(fh)
	if testHookPostMove != nil {
		got = testHookPostMove(got)
	}
	if err != nil || got != want {
		p.c.Add(ClassGuardRefused, 1)
		p.c.Alarms++
		return
	}
	if testHookBeforeFix != nil {
		testHookBeforeFix(p.vol + want)
	}
	// The link count again, through the same handle, immediately before the
	// descriptor rewrite (S1): a link created after the rename would let the
	// rewrite reach another file. Then nothing is rewritten (the file keeps
	// staging's Administrators and SYSTEM entries), it is a refusal, and the
	// alarm is raised.
	if fi, err := fileInfo(fh); err != nil || fi.NumberOfLinks > 1 {
		p.c.Add(ClassGuardRefused, 1)
		p.c.Alarms++
		return
	}
	p.c.Restored++
	p.c.BytesRestored += size
	if err := fixDescriptor(fh); err != nil {
		// The file is in place with the entries staging handed down, which
		// grant Administrators and SYSTEM only: nothing is opened up, but
		// the descriptor is not what the ADR promises, so it is counted.
		p.c.Restored--
		p.c.BytesRestored -= size
		p.c.Add(ClassOther, 1)
	}
}

// openStagedFileAt opens a staged file relative to its held folder: once,
// without following a reparse point, as a non-directory, shared for reading
// only (P22-D2 S2, S3).
func openStagedFileAt(dir windows.Handle, name string) (windows.Handle, error) {
	return ntAt(dir, name, stagedAccess, windows.FILE_SHARE_READ, ntDispOpen, windows.FILE_NON_DIRECTORY_FILE)
}

// stagedNotRegular reports whether the staged entry name, which a
// non-directory open refused, is a folder or a reparse point (a refusal, not a
// failure). It only reads attributes, relative to the held folder.
func stagedNotRegular(dir windows.Handle, name string) bool {
	h, err := openAt(dir, name, windows.FILE_READ_ATTRIBUTES, shareAll)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	ti, err := tagOf(h)
	return err == nil && (ti.dir() || ti.reparse())
}

// compareChunk is how much of each file sameContent reads at a time: memory
// stays bounded (two buffers) whatever the file's size.
const compareChunk = 64 << 10

// sameContent reports whether the destination file name, in the folder held
// as dh (final path dPath), has exactly the content of the staged file held
// as fh (size bytes, in the staged folder held as sh): ADR 0035, Decision 2.
// Sizes first; then both unnamed data streams are read and compared byte for
// byte, in compareChunk pieces. Timestamps, owner, DACL, attributes and other
// streams are never compared (Decision 3).
//
// Both files are read through handles opened here, relative to their held
// folders, without following a reparse point (ntAt), as non-directories: the
// destination shared for reading only, so no other program can write it while
// it is compared, its tag and exact name checked through its own handle; the
// staged file through a second read handle whose file id must equal fh's, so
// the bytes compared are those of the file that would be moved. A destination
// with any reparse tag (a placeholder, a deduplicated file) is not compared:
// what such a handle reads is not proven to be the file's content.
//
// Any failure (an open refused, a sharing violation, access denied, an I/O
// error, a short read) reports false, and the caller replaces the file as ADR
// 0027 does, counting the outcome there (Decision 4). It never reports true
// without having compared every byte.
func sameContent(sh, fh windows.Handle, name string, size uint64, dh windows.Handle, dPath string) bool {
	dst, err := ntAt(dh, name, windows.FILE_READ_DATA|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ,
		ntDispOpen, windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SEQUENTIAL_ONLY)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(dst)
	if ti, err := tagOf(dst); err != nil || ti.reparse() || ti.dir() || !chainOK(dst, dPath, name) {
		return false
	}
	di, err := fileInfo(dst)
	if err != nil || sizeOf(di) != size {
		return false
	}
	// The staged file again, for reading: fh holds it shared for reading only
	// and with DELETE, so this open shares DELETE and asks only to read.
	src, err := ntAt(sh, name, windows.FILE_READ_DATA|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE, ntDispOpen, windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SEQUENTIAL_ONLY)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(src)
	si, err := fileInfo(src)
	if err != nil {
		return false
	}
	fi, err := fileInfo(fh)
	if err != nil || !sameFile(si, fi) || sizeOf(si) != size {
		return false
	}
	a, b := make([]byte, compareChunk), make([]byte, compareChunk)
	for off := uint64(0); off < size; {
		n := uint64(compareChunk)
		if size-off < n {
			n = size - off
		}
		if !readAt(src, a[:n], off) || !readAt(dst, b[:n], off) || !bytes.Equal(a[:n], b[:n]) {
			return false
		}
		off += n
	}
	// Neither file may hold more than size bytes: both are shared for reading
	// only, so neither can have grown, and this checks it rather than assume it.
	return atEOF(src, size) && atEOF(dst, size)
}

// sameFile reports whether two handles' information names one file.
func sameFile(a, b windows.ByHandleFileInformation) bool {
	return a.VolumeSerialNumber == b.VolumeSerialNumber && a.FileIndexHigh == b.FileIndexHigh && a.FileIndexLow == b.FileIndexLow
}

// readAt fills buf from the file held as h at offset off (a positioned read,
// whatever the handle's file pointer), or reports false.
func readAt(h windows.Handle, buf []byte, off uint64) bool {
	for len(buf) > 0 {
		ov := windows.Overlapped{Offset: uint32(off), OffsetHigh: uint32(off >> 32)}
		var done uint32
		if err := windows.ReadFile(h, buf, &done, &ov); err != nil || done == 0 {
			return false
		}
		buf = buf[done:]
		off += uint64(done)
	}
	return true
}

// atEOF reports whether a read at off finds the end of the file.
func atEOF(h windows.Handle, off uint64) bool {
	var one [1]byte
	ov := windows.Overlapped{Offset: uint32(off), OffsetHigh: uint32(off >> 32)}
	var done uint32
	err := windows.ReadFile(h, one[:], &done, &ov)
	return (err == nil && done == 0) || errors.Is(err, windows.ERROR_HANDLE_EOF)
}

// countItemsAt is how many items a refused staged entry (name, in the folder
// held as parent) stands for: the files below a folder (at least one, the
// folder itself), or one for a file. Opens are relative and never descend a
// reparse point.
func countItemsAt(parent windows.Handle, name string) int64 {
	h, err := openAt(parent, name, holdAccess, shareRW)
	if err != nil {
		return 1
	}
	defer windows.CloseHandle(h)
	ti, err := tagOf(h)
	if err != nil || ti.reparse() || !ti.dir() {
		return 1
	}
	var n int64
	countFiles(h, &n)
	if n == 0 {
		return 1
	}
	return n
}

func countFiles(h windows.Handle, n *int64) {
	ents, err := listDir(h)
	if err != nil {
		return
	}
	for _, e := range ents {
		if e.attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || e.attrs&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
			*n++
			continue
		}
		ch, err := openAt(h, e.name, holdAccess, shareRW)
		if err != nil {
			continue
		}
		if ti, err := tagOf(ch); err == nil && !ti.reparse() && ti.dir() {
			countFiles(ch, n)
		}
		_ = windows.CloseHandle(ch)
	}
}

// fixDescriptor applies a moved file's explicit entries again with
// UNPROTECTED_DACL_SECURITY_INFORMATION through its own handle: a move keeps
// the inherited entries staging handed down and does not pick up the new
// parent's (p22-spike.md:496-507), so staging's are dropped and the new
// parent's picked up. A protected descriptor is kept as restored.
func fixDescriptor(h windows.Handle) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	ctl, _, err := sd.Control()
	if err != nil {
		return err
	}
	if ctl&windows.SE_DACL_PROTECTED != 0 {
		return nil
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	explicit, err := explicitOnly(dacl)
	if err != nil {
		return err
	}
	return windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, explicit, nil)
}

// explicitOnly builds a new ACL holding the ACEs of dacl that are not marked
// inherited, in their order, byte for byte.
func explicitOnly(dacl *windows.ACL) (*windows.ACL, error) {
	var aces [][]byte
	if dacl != nil {
		for i := uint32(0); i < uint32(dacl.AceCount); i++ {
			var ace *windows.ACCESS_ALLOWED_ACE
			if err := windows.GetAce(dacl, i, &ace); err != nil {
				return nil, err
			}
			if ace.Header.AceFlags&windows.INHERITED_ACE != 0 {
				continue
			}
			raw := unsafe.Slice((*byte)(unsafe.Pointer(ace)), int(ace.Header.AceSize))
			aces = append(aces, append([]byte(nil), raw...))
		}
	}
	return buildACL(aces), nil
}

// buildACL lays out an ACL (revision ACL_REVISION_DS) from raw ACE bytes.
func buildACL(aces [][]byte) *windows.ACL {
	size := 8
	for _, a := range aces {
		size += len(a)
	}
	// Backed by uint32s so the ACL is 4-byte aligned, as Windows requires.
	words := make([]uint32, (size+3)/4)
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), len(words)*4)
	buf[0] = 4 // ACL_REVISION_DS
	*(*uint16)(unsafe.Pointer(&buf[2])) = uint16(size)
	*(*uint16)(unsafe.Pointer(&buf[4])) = uint16(len(aces))
	off := 8
	for _, a := range aces {
		copy(buf[off:], a)
		off += len(a)
	}
	return (*windows.ACL)(unsafe.Pointer(&buf[0]))
}
