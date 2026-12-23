//go:build !windows

package updater

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// holdStaged off Windows, where an open file does not stop a rename or a
// delete: the hold is modelled by the stricter fault, every copy out of
// staging failing while it lasts.
func holdStaged(t *testing.T, path string) (release func()) {
	t.Helper()
	old := openCopySource
	openCopySource = func(p string) (*os.File, error) {
		if filepath.Dir(p) == filepath.Dir(path) {
			return nil, errors.New("injected: held by Windows Installer")
		}
		return old(p)
	}
	t.Cleanup(func() { openCopySource = old })
	return func() { openCopySource = old }
}
