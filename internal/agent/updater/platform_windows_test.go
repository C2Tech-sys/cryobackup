//go:build windows

package updater

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// diskFullError is a sample of the error isDiskFull recognises.
var diskFullError error = windows.ERROR_DISK_FULL

// writeTestMSI creates a minimal Windows Installer database at path holding
// only a Property table with ProductVersion = version (tests: a package whose
// version can be read, which installs nothing and is never run).
func writeTestMSI(path, version string) error {
	if err := modMsi.Load(); err != nil {
		return err
	}
	p16, _ := windows.UTF16PtrFromString(path)
	var db uintptr
	if r, _, _ := procMsiOpenDatabaseW.Call(uintptr(unsafe.Pointer(p16)), msiDBOpenCreate, uintptr(unsafe.Pointer(&db))); r != 0 {
		return syscall.Errno(r)
	}
	defer procMsiCloseHandle.Call(db)
	exec := func(sql string, rec uintptr) error {
		q, _ := windows.UTF16PtrFromString(sql)
		var view uintptr
		if r, _, _ := procMsiDatabaseOpenViewW.Call(db, uintptr(unsafe.Pointer(q)), uintptr(unsafe.Pointer(&view))); r != 0 {
			return syscall.Errno(r)
		}
		defer procMsiCloseHandle.Call(view)
		if r, _, _ := procMsiViewExecute.Call(view, rec); r != 0 {
			return syscall.Errno(r)
		}
		return nil
	}
	if err := exec("CREATE TABLE `Property` (`Property` CHAR(72) NOT NULL, `Value` LONGCHAR NOT NULL PRIMARY KEY `Property`)", 0); err != nil {
		return err
	}
	rec, _, _ := procMsiCreateRecord.Call(2)
	defer procMsiCloseHandle.Call(rec)
	k, _ := windows.UTF16PtrFromString("ProductVersion")
	v, _ := windows.UTF16PtrFromString(version)
	procMsiRecordSetStringW.Call(rec, 1, uintptr(unsafe.Pointer(k)))
	procMsiRecordSetStringW.Call(rec, 2, uintptr(unsafe.Pointer(v)))
	if err := exec("INSERT INTO `Property` (`Property`, `Value`) VALUES (?, ?)", rec); err != nil {
		return err
	}
	if r, _, _ := procMsiDatabaseCommit.Call(db); r != 0 {
		return syscall.Errno(r)
	}
	return nil
}

// An unsigned file has no valid Authenticode signature; nothing is trusted
// by default.
func TestWinTrustRefusesAnUnsignedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unsigned.msi")
	if err := os.WriteFile(path, []byte("not signed"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, w := range []WinTrust{{}, {noRevocation: true}} {
		if err := w.Verify(path, "Anyone"); !errors.Is(err, ErrAuthenticodeInvalid) {
			t.Fatalf("Verify(unsigned) = %v, want ErrAuthenticodeInvalid", err)
		}
	}
	if err := (WinTrust{}).Verify(filepath.Join(t.TempDir(), "missing.msi"), "Anyone"); !errors.Is(err, ErrAuthenticodeInvalid) {
		t.Fatalf("Verify(missing) = %v", err)
	}
}

// A signed file with an embedded signature, when this machine has one that
// verifies offline: the publisher rule is applied to the real signer.
func TestWinTrustAppliesThePublisherToTheRealSigner(t *testing.T) {
	pf := os.Getenv("ProgramFiles")
	for _, c := range []struct{ file, publisher string }{
		{filepath.Join(pf, "Git", "git-bash.exe"), "Johannes Schindelin"},
		{filepath.Join(pf, "PowerShell", "7", "pwsh.exe"), "Microsoft Corporation"},
		{filepath.Join(pf, "Microsoft VS Code", "Code.exe"), "Microsoft Corporation"},
	} {
		w := WinTrust{noRevocation: true} // no network in tests
		if err := w.Verify(c.file, "Not The Publisher"); !errors.Is(err, ErrPublisherMismatch) {
			continue // not here, or not signed with an embedded signature
		}
		if err := w.Verify(c.file, c.publisher); err != nil {
			t.Fatalf("%s with its own publisher %q: %v", c.file, c.publisher, err)
		}
		if err := w.Verify(c.file, strings.ToLower(c.publisher)); err != nil {
			t.Fatalf("%s: the publisher match is not case-insensitive: %v", c.file, err)
		}
		t.Logf("checked against the signer of %s", c.file)
		return
	}
	t.Skip("no file with an embedded Authenticode signature found on this machine")
}

func TestMSIProductVersionReadsTheProperty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.msi")
	if err := writeTestMSI(path, "0.4.2"); err != nil {
		t.Fatalf("create a test package: %v", err)
	}
	v, err := MSIProductVersion(path)
	if err != nil || v != "0.4.2" {
		t.Fatalf("MSIProductVersion = %q, %v", v, err)
	}
	junk := filepath.Join(t.TempDir(), "junk.msi")
	_ = os.WriteFile(junk, []byte("junk"), 0o600)
	if _, err := MSIProductVersion(junk); err == nil {
		t.Fatal("a file that is no package has a version")
	}
}

func TestDiskFullIsRecognised(t *testing.T) {
	if !isDiskFull(&os.PathError{Op: "write", Path: "x", Err: windows.ERROR_DISK_FULL}) ||
		!isDiskFull(windows.ERROR_HANDLE_DISK_FULL) || isDiskFull(windows.ERROR_ACCESS_DENIED) {
		t.Fatal("isDiskFull")
	}
	if OSBuild() < 10240 {
		t.Fatalf("OSBuild = %d", OSBuild())
	}
}
