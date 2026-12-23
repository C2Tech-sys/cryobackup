package updater

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

// ExecRunner is the production Runner: the program runs as a child of the
// calling process with a time limit and no console input or output (msiexec
// and schtasks write their own logs). On timeout the child is killed and the
// result is -1 with an error; Windows Installer itself may still be finishing
// the transaction, which the next msiexec call waits for (exit 1618).
type ExecRunner struct{}

// Run runs name with args.
func (ExecRunner) Run(ctx context.Context, timeout time.Duration, name string, args ...string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	err := cmd.Run()
	if ctx.Err() != nil {
		return -1, errors.New("updater: " + name + " ran out of its time limit")
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}
