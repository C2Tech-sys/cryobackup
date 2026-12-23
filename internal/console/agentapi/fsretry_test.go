package agentapi

import (
	"errors"
	"io/fs"
	"os"
	"testing"
	"time"
)

// fsRetryWindow bounds how long retryFS waits for a file handle to be released.
const fsRetryWindow = 5 * time.Second

// retryFS runs op until it succeeds, for at most fsRetryWindow, and fails the test with the last
// error if it never does. Use it for a test that removes or replaces a file the code under test
// has just served. On Windows a file that is still open cannot be removed (Go opens without
// FILE_SHARE_DELETE), and a handler's deferred Close runs a moment after the client has the whole
// body; a virus scanner holding a fresh file has the same effect. Nothing is ignored: an error
// that outlasts the window fails the test.
func retryFS(t *testing.T, what string, op func() error) {
	t.Helper()
	deadline := time.Now().Add(fsRetryWindow)
	for {
		err := op()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: still failing after %s: %v", what, fsRetryWindow, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// removeIfPresent is os.Remove that treats an already-absent name as done.
func removeIfPresent(name string) error {
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
