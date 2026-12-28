//go:build windows

package updater

import "testing"

// The real flush of a guard task needs an elevated process and a registered task: CI's selfupdate job and the power
// cuts of the updates lab drill do that. Here: a registration that is not there is an error, never a silent success.
func TestPersistTaskNeedsARegisteredTask(t *testing.T) {
	if err := persistTask("CryoBackup test: no such task"); err == nil {
		t.Error("a task without a file was persisted")
	}
	if err := flushRegistryKey(taskTree + `\CryoBackup test: no such task`); err == nil {
		t.Error("a task without a registration was persisted")
	}
	if err := flushRegistryKey(`SOFTWARE\Microsoft\Windows NT\CurrentVersion`); err != nil {
		t.Errorf("flush of a key that exists: %v", err)
	}
}
