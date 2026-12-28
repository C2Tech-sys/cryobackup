//go:build !windows

package updater

import "errors"

func persistTask(string) error { return errors.New("updater: scheduled tasks exist on Windows only") }
