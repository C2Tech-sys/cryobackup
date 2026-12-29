package updater

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// What production flushes: a guard that is only registered, or a file without its registration, does not survive a
// power cut (measured in the updates lab drill).
func TestPersistFlushesFileAndRegistration(t *testing.T) {
	oldFile, oldHive, oldVolume, oldDelay := flushTaskFile, flushHive, flushVolume, writeRetryDelay
	t.Cleanup(func() { flushTaskFile, flushHive, flushVolume, writeRetryDelay = oldFile, oldHive, oldVolume, oldDelay })
	writeRetryDelay = time.Microsecond
	var calls []string
	fileFails, hiveErr := 0, error(nil)
	flushTaskFile = func(p string) error {
		calls = append(calls, "file "+p[strings.LastIndexAny(p, `/\`)+1:])
		if fileFails > 0 {
			fileFails--
			return errors.New("sharing violation")
		}
		return nil
	}
	flushHive = func(k string) error { calls = append(calls, "hive "+k); return hiveErr }
	flushVolume = func() error { calls = append(calls, "volume"); return nil }
	run := func(f func() error) ([]string, error) { calls = nil; err := f(); return calls, err }
	guard := func() error { return SchTasks{}.Persist(TaskGuard) }

	file, hive := "file "+TaskGuard, "hive "+taskTree+`\`+TaskGuard
	if got, err := run(guard); err != nil || !slices.Equal(got, []string{file, hive}) {
		t.Errorf("Persist: %q %v", got, err)
	}
	fileFails = 2 // a scanner lets go
	if got, err := run(guard); err != nil || !slices.Equal(got, []string{file, file, file, hive}) {
		t.Errorf("a file held for a moment: %q %v", got, err)
	}
	fileFails = 99
	if got, err := run(guard); err == nil || slices.Contains(got, hive) {
		t.Errorf("a file held for good: %q %v", got, err)
	}
	fileFails, hiveErr = 0, errors.New("no such key")
	if _, err := run(guard); err == nil {
		t.Error("a registration that was not flushed is no error")
	}
	hiveErr = nil
	if got, err := run(SchTasks{}.PersistInstall); err != nil ||
		!slices.Equal(got, []string{"volume", `hive SOFTWARE\Microsoft`, `hive SYSTEM\CurrentControlSet\Services`}) {
		t.Errorf("PersistInstall: %q %v", got, err)
	}
	hiveErr = errors.New("denied")
	if _, err := run(SchTasks{}.PersistInstall); err == nil {
		t.Error("PersistInstall hides a failed flush")
	}
}
