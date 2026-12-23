//go:build windows

package updater

import (
	"context"
	"errors"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// systemDir is the Windows system folder (C:\Windows\System32), read from the
// OS rather than from the environment.
func systemDir() string {
	if d, err := windows.GetSystemDirectory(); err == nil && d != "" {
		return d
	}
	return `C:\Windows\System32`
}

// isDiskFull reports a write that failed for want of space.
func isDiskFull(err error) bool {
	var e syscall.Errno
	if errors.As(err, &e) {
		return e == windows.ERROR_DISK_FULL || e == windows.ERROR_HANDLE_DISK_FULL
	}
	return false
}

// OSBuild is the Windows build number (RtlGetVersion: not subject to the
// compatibility shims of GetVersionEx).
func OSBuild() int {
	if v := windows.RtlGetVersion(); v != nil {
		return int(v.BuildNumber)
	}
	return 0
}

var (
	modMsi                    = windows.NewLazySystemDLL("msi.dll")
	procMsiOpenDatabaseW      = modMsi.NewProc("MsiOpenDatabaseW")
	procMsiDatabaseOpenViewW  = modMsi.NewProc("MsiDatabaseOpenViewW")
	procMsiViewExecute        = modMsi.NewProc("MsiViewExecute")
	procMsiViewFetch          = modMsi.NewProc("MsiViewFetch")
	procMsiRecordGetStringW   = modMsi.NewProc("MsiRecordGetStringW")
	procMsiCloseHandle        = modMsi.NewProc("MsiCloseHandle")
	procMsiDatabaseCommit     = modMsi.NewProc("MsiDatabaseCommit")
	procMsiRecordSetStringW   = modMsi.NewProc("MsiRecordSetStringW")
	procMsiCreateRecord       = modMsi.NewProc("MsiCreateRecord")
	msiDBOpenReadOnly         = uintptr(0) // MSIDBOPEN_READONLY
	msiDBOpenCreate           = uintptr(3) // MSIDBOPEN_CREATE
	errMsiNoProductVersion    = errors.New("updater: the MSI has no ProductVersion")
	errMsiNotReadable         = errors.New("updater: the file is not a readable Windows Installer package")
	productVersionQuery       = "SELECT `Value` FROM `Property` WHERE `Property`='ProductVersion'"
	msiErrorNoMoreItems       = uintptr(259) // ERROR_NO_MORE_ITEMS
	msiErrorMoreData          = uintptr(234) // ERROR_MORE_DATA
	msiProductVersionMaxChars = 64
)

// MSIProductVersion reads the ProductVersion property of an MSI package
// through msi.dll, read-only (MsiOpenDatabase does not install or run
// anything in the package).
func MSIProductVersion(path string) (string, error) {
	if err := modMsi.Load(); err != nil {
		return "", err
	}
	p16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", errMsiNotReadable
	}
	var db uintptr
	if r, _, _ := procMsiOpenDatabaseW.Call(uintptr(unsafe.Pointer(p16)), msiDBOpenReadOnly, uintptr(unsafe.Pointer(&db))); r != 0 {
		return "", errMsiNotReadable
	}
	defer procMsiCloseHandle.Call(db)
	q16, _ := windows.UTF16PtrFromString(productVersionQuery)
	var view uintptr
	if r, _, _ := procMsiDatabaseOpenViewW.Call(db, uintptr(unsafe.Pointer(q16)), uintptr(unsafe.Pointer(&view))); r != 0 {
		return "", errMsiNotReadable
	}
	defer procMsiCloseHandle.Call(view)
	if r, _, _ := procMsiViewExecute.Call(view, 0); r != 0 {
		return "", errMsiNotReadable
	}
	var rec uintptr
	r, _, _ := procMsiViewFetch.Call(view, uintptr(unsafe.Pointer(&rec)))
	if r == msiErrorNoMoreItems {
		return "", errMsiNoProductVersion
	}
	if r != 0 {
		return "", errMsiNotReadable
	}
	defer procMsiCloseHandle.Call(rec)
	buf := make([]uint16, msiProductVersionMaxChars)
	n := uint32(len(buf))
	if r, _, _ := procMsiRecordGetStringW.Call(rec, 1, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n))); r != 0 {
		if r == msiErrorMoreData {
			return "", errMsiNoProductVersion // a version is a few characters; anything longer is not one
		}
		return "", errMsiNotReadable
	}
	return windows.UTF16ToString(buf[:n]), nil
}

// SCM controls the agent's Windows service for the guard: stop it before the
// new version is removed, start it if the reinstall left it stopped.
type SCM struct {
	// Name is the service name (service.Name).
	Name string
}

// Stop asks the service to stop and waits until it has, or ctx ends. A
// service that is not installed or already stopped is not an error.
func (s SCM) Stop(ctx context.Context) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	h, err := m.OpenService(s.Name)
	if err != nil {
		return nil // not installed: nothing to stop
	}
	defer h.Close()
	st, err := h.Query()
	if err != nil {
		return err
	}
	if st.State == svc.Stopped {
		return nil
	}
	if st.State != svc.StopPending {
		if _, err := h.Control(svc.Stop); err != nil {
			return err
		}
	}
	return waitState(ctx, h, svc.Stopped)
}

// Start starts the service when it is installed and not running.
func (s SCM) Start(ctx context.Context) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	h, err := m.OpenService(s.Name)
	if err != nil {
		return err
	}
	defer h.Close()
	st, err := h.Query()
	if err != nil {
		return err
	}
	if st.State == svc.Running || st.State == svc.StartPending {
		return nil
	}
	if err := h.Start(); err != nil {
		return err
	}
	return waitState(ctx, h, svc.Running)
}

func waitState(ctx context.Context, h *mgr.Service, want svc.State) error {
	for {
		st, err := h.Query()
		if err != nil {
			return err
		}
		if st.State == want {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

var procGetTickCount64 = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetTickCount64")

// BootTime is when Windows started: now minus GetTickCount64. Zero when it
// cannot be read.
func BootTime() time.Time {
	if procGetTickCount64.Find() != nil {
		return time.Time{}
	}
	ms, _, _ := procGetTickCount64.Call()
	return time.Now().Add(-time.Duration(ms) * time.Millisecond)
}
