package restic

import (
	"errors"
	"strings"
	"testing"
)

// PL-L item 2 (ADR 0036): the console's browse ls runs with --no-lock. The Kind table has no
// per-Kind flag list: Common.Extra is checked against forbiddenFlags for every builder, and
// --no-lock is not on it. This pins that Ls renders it after the command and that every other
// safety rule still applies beside it.
func TestPLLLsCarriesNoLockAndKeepsTheSafetyRules(t *testing.T) {
	id := strings.Repeat("ab", 32)
	c, err := Ls(id, "/C/Users", Common{Extra: []string{"--no-cache", "--no-lock"}})
	if err != nil {
		t.Fatal(err)
	}
	if c.Kind != KindLs || c.Kind.Recorded() {
		t.Fatalf("kind %q (recorded %v), want ls, not recorded", c.Kind, c.Kind.Recorded())
	}
	if got, want := strings.Join(c.Args, " "), "ls --json "+id+" /C/Users --no-cache --no-lock"; got != want {
		t.Fatalf("args %q, want %q", got, want)
	}
	for _, f := range ForbiddenFlags() {
		if f == "--no-lock" {
			t.Fatal("--no-lock is a forbidden flag")
		}
	}
	for name, extra := range map[string][]string{
		"remove-all": {"--no-lock", "--remove-all"},
		"prune":      {"--no-lock", "--prune"},
		"separator":  {"--no-lock", "--"},
		"repo":       {"--no-lock", "--repo=x"},
	} {
		if _, err := Ls(id, "/", Common{Extra: extra}); !errors.Is(err, ErrInvalidOption) {
			t.Errorf("%s beside --no-lock: error %v, want ErrInvalidOption", name, err)
		}
	}
	// An ls stopped by a signal maps like before: interrupted, never a storage verdict.
	if got := Map(KindLs, 130, Evidence{Stderr: ClassNetwork}); got.Outcome != OutcomeInterrupted {
		t.Fatalf("ls exit 130 maps to %+v, want outcome interrupted", got)
	}
}
