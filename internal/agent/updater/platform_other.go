//go:build !windows

package updater

import (
	"context"
	"errors"
	"syscall"
	"time"
)

// errUnsupported: self-update installs Windows Installer packages; other
// platforms build the agent for CI and development only.
var errUnsupported = errors.New("updater: self-update is only available on Windows")

func systemDir() string { return "/usr/bin" }

func isDiskFull(err error) bool { return errors.Is(err, syscall.ENOSPC) }

// OSBuild is 0 off Windows: no Windows build, so no release installs.
func OSBuild() int { return 0 }

// MSIProductVersion is not available off Windows.
func MSIProductVersion(string) (string, error) { return "", errUnsupported }

// WinTrust is the Authenticode check; off Windows nothing verifies.
type WinTrust struct{ noRevocation bool }

// Verify fails closed off Windows.
func (WinTrust) Verify(string, string) error { return ErrAuthenticodeIncomplete }

// SCM is the service control of the guard; off Windows it does nothing.
type SCM struct{ Name string }

// Stop is not available off Windows.
func (SCM) Stop(context.Context) error { return errUnsupported }

// Start is not available off Windows.
func (SCM) Start(context.Context) error { return errUnsupported }

// BootTime is unknown off Windows: zero, which proves no restart, so a
// rollback that asked for one stays pending (rebootPending). The agent is
// Windows-only; off Windows the tests provide a boot time through Options.
func BootTime() time.Time { return time.Time{} }
