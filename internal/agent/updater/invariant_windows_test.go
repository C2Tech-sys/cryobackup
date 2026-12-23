//go:build windows

package updater

import (
	"testing"

	"golang.org/x/sys/windows"
)

// holdStaged holds path open the way Windows Installer holds its package:
// reading shared, deleting and renaming refused. A file that is not there
// is not held.
func holdStaged(t *testing.T, path string) (release func()) {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return func() {}
	}
	return func() { _ = windows.CloseHandle(h) }
}
