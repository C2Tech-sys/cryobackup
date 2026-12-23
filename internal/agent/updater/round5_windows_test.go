//go:build windows

package updater

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

// The verifier's repro, with a real Windows hold: the staged MSI open for
// reading without delete sharing, as msiexec holds its package while the new
// service already runs. A rename out of staging fails then; the copy needs
// only read sharing, so the confirmation puts the rollback copy in place and
// clears the record, and the staged file is left for a later clean-up.
func TestConfirmWhileTheStagedMSIIsHeldOpenWithoutDeleteSharing(t *testing.T) {
	f := newFixture(t)
	f.toInstalling()
	f.host.Release()
	f.setPhase(PhaseInstalled, func(h *Handoff) { h.InstallExitCode = ptr(0) })
	f.restart(testTarget)
	f.u.Startup(context.Background())

	staged := f.paths.Staged(testMSIName)
	name, err := windows.UTF16PtrFromString(staged)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)

	f.u.CheckedIn(f.u.Status())
	f.wantState(api.UpdateUpdated, "")
	if fileExists(f.paths.Handoff()) {
		t.Fatalf("the record stays although the copy could be made: phase %s", f.record().Phase)
	}
	if n := dirNames(t, f.paths.CurrentDir()); !slices.Equal(n, []string{testMSIName}) {
		t.Fatalf("I5: update\\current = %v", n)
	}
	if sum, _, err := fileSHA256(filepath.Join(f.paths.CurrentDir(), testMSIName)); err != nil || sum != sha(f.msi) {
		t.Fatalf("the rollback copy is not the release's MSI: %v", err)
	}
	if !fileExists(staged) {
		t.Fatal("the held staged file was removed (the hold allows no delete)")
	}
}
