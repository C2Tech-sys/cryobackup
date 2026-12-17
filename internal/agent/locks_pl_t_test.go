package agent

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// PL-T T3.

var rawLockRead = regexp.MustCompile(`"list",\s*"locks"|"cat",\s*"lock"|restic\.Command\{`)

// The lock reads are built by restic.ListLocks and restic.CatLock, which check the id and the
// forbidden flags. A command written out in internal/agent would skip both.
func TestAgentBuildsNoRawLockReadCommand(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no source files: %v", err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if m := rawLockRead.FindString(line); m != "" && !strings.Contains(line, "restic.Command{}") {
				t.Errorf("%s:%d writes a raw restic command (%s): use the builder in internal/restic", f, i+1, m)
			}
		}
	}
}
