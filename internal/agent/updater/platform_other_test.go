//go:build !windows

package updater

import "syscall"

// diskFullError is a sample of the error isDiskFull recognises.
var diskFullError error = syscall.ENOSPC
