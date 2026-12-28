//go:build windows

package updater

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// taskTree is where Task Scheduler keeps the tasks it knows, by name. A file
// in System32\Tasks without its entry here is no task: it never runs.
const taskTree = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Schedule\TaskCache\Tree`

var procRegFlushKey = windows.NewLazySystemDLL("advapi32.dll").NewProc("RegFlushKey")

// persistTask puts a registered task on the disk: its definition file and the
// registry hive that holds its registration, which Windows otherwise writes
// some time later.
func persistTask(name string) error {
	path := filepath.Join(systemDir(), "Tasks", name)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("updater: the task's file: %w", err)
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("updater: the task's file was not flushed: %w", err)
	}
	return flushRegistryKey(taskTree + `\` + name)
}

// flushRegistryKey writes the hive of a key below HKEY_LOCAL_MACHINE to the
// disk and returns when it is there. A key that does not exist is an error.
func flushRegistryKey(path string) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return fmt.Errorf("updater: the task's registration: %w", err)
	}
	defer k.Close()
	if r, _, _ := procRegFlushKey.Call(uintptr(k)); r != 0 {
		return fmt.Errorf("updater: the task's registration was not flushed: %w", windows.Errno(r))
	}
	return nil
}
