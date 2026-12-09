package maintain

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// PL-I item 2: the probe's `restic list keys` step runs under a Kind of its own. PL-C only relabelled
// it in the log; it still carried KindCatConfig. These pin the Kind and keep the safety rules of
// the command: --no-lock, the common tail, and the forbidden-flag check on Common.Extra.

// TestPLIListKeysCommandHasItsOwnKindAndKeepsNoLock: Kind is list_keys (not cat_config), the
// arguments are exactly `list keys --no-lock` followed by the common tail.
func TestPLIListKeysCommandHasItsOwnKindAndKeepsNoLock(t *testing.T) {
	cmd, err := listKeysCommand(restic.Common{Extra: []string{"-o", "x.y=z"}})
	if err != nil {
		t.Fatal(err)
	}
	if string(cmd.Kind) != "list_keys" {
		t.Fatalf("Kind = %q, want list_keys (it was cat_config)", cmd.Kind)
	}
	if cmd.Kind == restic.KindCatConfig {
		t.Fatal("the list step still runs under the cat_config Kind")
	}
	if got := strings.Join(cmd.Args, " "); got != "list keys --no-lock -o x.y=z" {
		t.Fatalf("args = %q, want %q", got, "list keys --no-lock -o x.y=z")
	}
	if cmd.Kind.Recorded() {
		t.Fatal("list_keys must not be a recorded run kind")
	}
}

// TestPLIListKeysCommandRefusesWhatEveryCommandRefuses: the safety checks of the Kind table apply to
// the new Kind as before: a forbidden flag in Extra, a negative option.
func TestPLIListKeysCommandRefusesWhatEveryCommandRefuses(t *testing.T) {
	for name, c := range map[string]restic.Common{
		"remove-all in extra": {Extra: []string{"--remove-all"}},
		"prune in extra":      {Extra: []string{"--prune"}},
		"password file":       {Extra: []string{"--password-file=x"}},
		"negative retry lock": {RetryLock: -time.Second},
		"negative upload":     {LimitUpload: -1},
	} {
		if _, err := listKeysCommand(c); err == nil {
			t.Errorf("%s: listKeysCommand accepted it", name)
		} else if !errors.Is(err, restic.ErrInvalidOption) {
			t.Errorf("%s: error %v does not wrap ErrInvalidOption", name, err)
		}
	}
}

// TestPLIProbeListRunIsMappedLikeTheCatConfigItProbes: restic.Map treats the new Kind like the
// cat_config it replaced for every exit code the probe reads (0, 10, 11, 12, 130, a network stderr).
func TestPLIProbeListRunIsMappedLikeTheCatConfigItProbes(t *testing.T) {
	for _, ev := range []struct {
		exit int
		ev   restic.Evidence
	}{
		{0, restic.Evidence{}}, {10, restic.Evidence{}}, {11, restic.Evidence{}}, {12, restic.Evidence{}},
		{130, restic.Evidence{}}, {1, restic.Evidence{Stderr: restic.ClassNetwork}}, {2, restic.Evidence{Stderr: restic.ClassTLS}},
	} {
		if got, want := restic.Map(restic.KindListKeys, ev.exit, ev.ev), restic.Map(restic.KindCatConfig, ev.exit, ev.ev); got != want {
			t.Errorf("exit %d: list_keys maps to %+v, cat_config to %+v", ev.exit, got, want)
		}
	}
}
