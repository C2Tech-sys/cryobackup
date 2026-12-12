//go:build windows

package supervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// TestLiveServiceModeStopRemovesTheLock (PL-F item 6) runs the pinned restic
// 0.19.1 (CRYO_RESTIC) against a local repository in service mode: a backup
// that holds its lock is stopped. Asked with CTRL_BREAK, restic exits 130 and
// leaves locks/ empty. Killed (a grace too short to finish), it leaves its
// lock, and a "restic unlock" (no --remove-all) run straight after Run
// returns removes it and says so: Run has waited until the killed process is
// gone, so restic sees the lock as stale (PL-F fix 1).
func TestLiveServiceModeStopRemovesTheLock(t *testing.T) {
	bin := os.Getenv("CRYO_RESTIC")
	if bin == "" {
		t.Skip("CRYO_RESTIC is not set: the live stop needs the pinned restic 0.19.1 binary")
	}
	b, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	env := restic.Env{Repository: repo, Password: "live-pl-f", CacheDir: filepath.Join(dir, "cache"), TempDir: dir}
	environ, err := env.Environ(baseEnvWithout(os.Environ()))
	if err != nil {
		t.Fatal(err)
	}
	initCmd := exec.Command(bin, "init", "-q")
	initCmd.Env = environ
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("restic init: %v %s", err, out)
	}
	locks := func() int {
		es, err := os.ReadDir(filepath.Join(repo, "locks"))
		if err != nil {
			t.Fatal(err)
		}
		return len(es)
	}
	spec := func(args []string, kind restic.Kind) Spec {
		return Spec{Binary: bin, ExpectedSHA256: hex.EncodeToString(sum[:]), Command: restic.Command{Kind: kind, Args: args},
			Env: env, NoWindow: true, ProgressInterval: 50 * time.Millisecond}
	}
	// A backup that holds its lock for up to a minute: its stdin is a command
	// that waits.
	hold := []string{"backup", "--json", "--host", "live", "--stdin-from-command", "--stdin-filename", "x", "--", "ping", "-n", "60", "127.0.0.1"}
	sup := New()
	stopWhenLocked := func(s *Spec) (context.Context, context.CancelCauseFunc) {
		ctx, cancel := context.WithCancelCause(context.Background())
		go func() {
			deadline := time.Now().Add(30 * time.Second)
			for time.Now().Before(deadline) {
				if es, _ := os.ReadDir(filepath.Join(repo, "locks")); len(es) > 0 {
					time.Sleep(300 * time.Millisecond)
					cancel(ErrServiceStop)
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			cancel(ErrServiceStop)
		}()
		return ctx, cancel
	}

	t.Run("asked to stop: graceful, no lock left", func(t *testing.T) {
		s := spec(hold, restic.KindBackup)
		s.CancelGrace = 20 * time.Second
		ctx, cancel := stopWhenLocked(&s)
		defer cancel(nil)
		res, err := sup.Run(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("exit %d mode %s killed %v outcome %s, locks left %d", res.ExitCode, res.CancelMode, res.Killed, res.Restic.Outcome, locks())
		if res.CancelMode != CancelGraceful || res.Killed || res.ExitCode != 130 {
			t.Fatalf("exit %d mode %q killed %v: restic must exit by itself on CTRL_BREAK", res.ExitCode, res.CancelMode, res.Killed)
		}
		if n := locks(); n != 0 {
			t.Fatalf("locks/ holds %d object(s) after a graceful stop, want none", n)
		}
	})

	t.Run("killed: the lock stays until restic unlock removes it", func(t *testing.T) {
		// No interrupt at all: restic cannot clean up before the kill.
		testHookNoInterrupt.Store(true)
		defer testHookNoInterrupt.Store(false)
		s := spec(hold, restic.KindBackup)
		ctx, cancel := stopWhenLocked(&s)
		defer cancel(nil)
		res, err := sup.Run(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("exit %d mode %s killed %v, locks left %d", res.ExitCode, res.CancelMode, res.Killed, locks())
		if !res.Killed || res.PID == 0 {
			t.Fatalf("killed %v pid %d: restic was terminated without an interrupt", res.Killed, res.PID)
		}
		if n := locks(); n != 1 {
			t.Fatalf("locks/ holds %d object(s) after a kill, want the killed restic's one", n)
		}
		u, err := sup.Run(context.Background(), spec([]string{"unlock"}, restic.KindUnlock))
		if err != nil || u.ExitCode != 0 {
			t.Fatalf("restic unlock: %v exit %d", err, u.ExitCode)
		}
		t.Logf("unlock stdout: %q", u.Stdout)
		if !strings.Contains(string(u.Stdout), "successfully removed 1 locks") {
			t.Errorf("unlock stdout = %q, want restic's removed-locks report", u.Stdout)
		}
		if n := locks(); n != 0 {
			t.Fatalf("locks/ holds %d object(s) after restic unlock, want none", n)
		}
	})
}
