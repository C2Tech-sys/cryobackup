package updater

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// A copy that another program holds without sharing (a virus scanner) cannot be
// checked: no lost copy, however long it is held.
func TestAHeldRollbackCopyIsNotLost(t *testing.T) {
	f := noOffer(t)
	p, err := windows.UTF16PtrFromString(filepath.Join(f.paths.CurrentDir(), "cryobackup-agent-"+testRunning+".msi"))
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	f.checkTwice()
	if s := f.status(); s != nil || f.ev.count(EventNoRollback) != 0 || f.u.copySuspect() {
		t.Fatalf("status %+v, events %v", s, f.ev.ids())
	}
}
