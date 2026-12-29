//go:build !windows

package updater

import "errors"

var errWindowsOnly = errors.New("updater: self-update exists on Windows only")

func syncFile(string) error         { return errWindowsOnly }
func syncVolume() error             { return errWindowsOnly }
func flushRegistryKey(string) error { return errWindowsOnly }
