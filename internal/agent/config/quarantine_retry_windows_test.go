//go:build windows

package config

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// PL-T T4: a scanner or indexer that briefly holds a file in the state tree makes the rename of
// the root fail with ERROR_ACCESS_DENIED (a handle that does not share DELETE inside a
// directory), and one on the root itself with ERROR_SHARING_VIOLATION. Both pass; the move waits.

// fastRetry shortens the retry so a test that must fail does not wait 5 s.
func fastRetry(t *testing.T, budget time.Duration) {
	t.Helper()
	ob, of := quarantineRetryBudget, quarantineRetryFirst
	t.Cleanup(func() { quarantineRetryBudget, quarantineRetryFirst = ob, of })
	quarantineRetryBudget, quarantineRetryFirst = budget, 10*time.Millisecond
}

// holdFile opens a file in the tree the way a scanner does (Go's os.Open shares read and write,
// not delete) and releases it after d.
func holdFile(t *testing.T, path string, d time.Duration, whileHeld func()) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	go func() {
		time.Sleep(d)
		if whileHeld != nil {
			whileHeld()
		}
		f.Close()
	}()
}

func TestQuarantineRootWaitsOutAFileHeldInTheTree(t *testing.T) {
	fastRetry(t, 5*time.Second)
	n := stubSuffixes(t, "0000000a", "0000000b")
	l := Layout{Root: filepath.Join(t.TempDir(), "CryoBackup")}
	files := plant(t, l.Root)
	holdFile(t, l.ConfigFile(), 300*time.Millisecond, nil)

	q, err := QuarantineRoot(l.Root, stamp)
	if err != nil {
		t.Fatalf("a file held for 300 ms: %v", err)
	}
	if *n != 1 {
		t.Errorf("%d names drawn: a wait must not consume a name", *n)
	}
	if _, err := os.Lstat(l.Root); !os.IsNotExist(err) {
		t.Errorf("the root is still there: %v", err)
	}
	for rel := range files {
		if _, err := os.Stat(filepath.Join(q.Path, rel)); err != nil {
			t.Errorf("%s did not move: %v", rel, err)
		}
	}
}

func TestQuarantineRootWaitsOutAHandleOnTheRoot(t *testing.T) {
	fastRetry(t, 5*time.Second)
	stubSuffixes(t, "0000000a")
	l := Layout{Root: filepath.Join(t.TempDir(), "CryoBackup")}
	plant(t, l.Root)
	// A handle on the directory that shares read and write but not delete: opening it to
	// rename is ERROR_SHARING_VIOLATION.
	p, _ := windows.UTF16PtrFromString(l.Root)
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	var release sync.Once
	closeHandle := func() { release.Do(func() { windows.CloseHandle(h) }) }
	t.Cleanup(closeHandle)
	if _, err := moveAside(l.Root, l.QuarantinePath(stamp, "ffffffff")); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("the precondition: moveAside with the root held = %v, want ERROR_SHARING_VIOLATION", err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		closeHandle()
	}()
	if _, err := QuarantineRoot(l.Root, stamp); err != nil {
		t.Fatalf("a handle on the root held for 300 ms: %v", err)
	}
}

// A folder in the tree that something opened without sharing it makes the scan for reparse points
// fail, before the rename is even tried. It is the same short hold, so it is waited out too.
func TestQuarantineRootWaitsOutAFolderTheScanCannotOpen(t *testing.T) {
	fastRetry(t, 5*time.Second)
	n := stubSuffixes(t, "0000000a", "0000000b")
	l := Layout{Root: filepath.Join(t.TempDir(), "CryoBackup")}
	plant(t, l.Root)
	p, _ := windows.UTF16PtrFromString(filepath.Dir(l.ConfigFile()))
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	var release sync.Once
	closeHandle := func() { release.Do(func() { windows.CloseHandle(h) }) }
	t.Cleanup(closeHandle)
	if err := scanForReparse(l); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("the precondition: the scan with a folder held = %v, want ERROR_SHARING_VIOLATION", err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		closeHandle()
	}()
	if _, err := QuarantineRoot(l.Root, stamp); err != nil {
		t.Fatalf("a folder held for 300 ms: %v", err)
	}
	if *n != 1 {
		t.Errorf("%d names drawn: a wait must not consume a name", *n)
	}
}

// A file held for good fails in bounded time, with the error as before, and nothing moved.
func TestQuarantineRootGivesUpOnAFileHeldForGood(t *testing.T) {
	// The time a person waits at --repair-acl: long enough for a scanner, short enough to sit out.
	if quarantineRetryBudget < 3*time.Second || quarantineRetryBudget > 10*time.Second {
		t.Errorf("the retry waits %v in all, want about 5 s", quarantineRetryBudget)
	}
	fastRetry(t, 400*time.Millisecond)
	stubSuffixes(t, "0000000a", "0000000b", "0000000c")
	l := Layout{Root: filepath.Join(t.TempDir(), "CryoBackup")}
	plant(t, l.Root)
	holdFile(t, l.ConfigFile(), time.Hour, nil)

	start := time.Now()
	_, err := QuarantineRoot(l.Root, stamp)
	if el := time.Since(start); el > 3*time.Second {
		t.Errorf("gave up after %v, want about the 400 ms budget", el)
	} else if el < 300*time.Millisecond {
		t.Errorf("gave up after %v: it did not wait", el)
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("error = %v, want the access denied of today", err)
	}
	if _, err := os.Stat(l.ConfigFile()); err != nil {
		t.Errorf("the root was moved: %v", err)
	}
	if q := l.Quarantines(); len(q) != 0 {
		t.Errorf("a quarantine appeared: %v", q)
	}
}

// The wait widens the window in which a reparse point could be planted: it is scanned for again.
func TestQuarantineRootScansAgainBeforeARetry(t *testing.T) {
	fastRetry(t, 5*time.Second)
	stubSuffixes(t, "0000000a", "0000000b")
	base := t.TempDir()
	elsewhere := filepath.Join(base, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	l := Layout{Root: filepath.Join(base, "CryoBackup")}
	plant(t, l.Root)
	holdFile(t, l.ConfigFile(), 100*time.Millisecond, func() {
		// Not link(): a skip must not come from a goroutine.
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(l.Root, "journal"), elsewhere).CombinedOutput(); err != nil {
			t.Errorf("cannot plant a junction (%v: %s)", err, out)
		}
		// Keep the file held until a retry has certainly scanned again: the waits double from 10 ms.
		time.Sleep(time.Second)
	})

	_, err := QuarantineRoot(l.Root, stamp)
	if !errors.Is(err, ErrReparsePoint) {
		t.Fatalf("a junction planted during the wait: %v, want ErrReparsePoint", err)
	}
	if _, err := os.Stat(l.ConfigFile()); err != nil {
		t.Errorf("the tree was moved anyway: %v", err)
	}
	if q := l.Quarantines(); len(q) != 0 {
		t.Errorf("a quarantine appeared: %v", q)
	}
}

func TestRetryableMoveErrors(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{windows.ERROR_ACCESS_DENIED, true},
		{windows.ERROR_SHARING_VIOLATION, true},
		{errors.New("wrapped: " + windows.ERROR_ACCESS_DENIED.Error()), false}, // text alone is not the error
		{windows.ERROR_ALREADY_EXISTS, false},
		{windows.ERROR_NOT_SAME_DEVICE, false},
		{windows.ERROR_PATH_NOT_FOUND, false},
		{ErrReparsePoint, false},
		{ErrQuarantineExists, false},
		{nil, false},
	} {
		if got := retryableMoveErr(c.err); got != c.want {
			t.Errorf("retryableMoveErr(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}
