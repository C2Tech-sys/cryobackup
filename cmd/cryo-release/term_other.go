//go:build !windows && !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package main

import (
	"errors"
	"os"
)

// echoOff is not available on this system: the passphrase cannot be asked
// for without echo, so it is not asked for at all.
func echoOff(*os.File) (func(), error) {
	return nil, errors.New("no console without echo on this system")
}
