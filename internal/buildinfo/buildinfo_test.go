package buildinfo

import (
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

func TestStringIncludesEveryField(t *testing.T) {
	got := String("cryo-console")
	for _, want := range []string{"cryo-console", Version, Commit, Date} {
		if !strings.Contains(got, want) {
			t.Fatalf("String() = %q, missing %q", got, want)
		}
	}
}

// A plain build trusts no release key and names no publisher, so it never
// updates itself (ADR 0041 decision 2); the build sets both with -X.
func TestSelfUpdateAnchorsAreEmptyByDefault(t *testing.T) {
	if ReleaseKeys != "" || Publisher != "" {
		t.Fatalf("ReleaseKeys = %q, Publisher = %q; both must be empty unless the build sets them", ReleaseKeys, Publisher)
	}
	keys, err := release.ParseTrustedKeys(ReleaseKeys)
	if err != nil || len(keys) != 0 {
		t.Fatalf("the default ReleaseKeys parse as %v, %v; want no keys and no error", keys, err)
	}
}
