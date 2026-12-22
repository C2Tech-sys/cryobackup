//go:build windows

package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// echoOff turns off echo on the console behind f and returns the function that
// restores its previous mode. It fails when f is not a console (redirected
// input), so a passphrase is never read from a pipe by accident.
func echoOff(f *os.File) (restore func(), err error) {
	h := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return nil, err
	}
	hidden := mode&^windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT
	if err := windows.SetConsoleMode(h, hidden); err != nil {
		return nil, err
	}
	return func() { _ = windows.SetConsoleMode(h, mode) }, nil
}
