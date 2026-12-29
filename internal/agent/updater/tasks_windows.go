//go:build windows

package updater

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var procRegFlushKey = windows.NewLazySystemDLL("advapi32.dll").NewProc("RegFlushKey")

// syncFile flushes a file that another program wrote.
func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// syncVolume flushes every file of the system volume (FlushFileBuffers on the
// volume; it needs an administrator, which the service is).
func syncVolume() error { return syncFile(`\\.\` + filepath.VolumeName(systemDir())) }

// flushRegistryKey writes the hive of a key below HKEY_LOCAL_MACHINE to the
// disk and returns when it is there. A key that does not exist is an error.
func flushRegistryKey(path string) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer k.Close()
	if r, _, _ := procRegFlushKey.Call(uintptr(k)); r != 0 {
		return windows.Errno(r)
	}
	return nil
}
