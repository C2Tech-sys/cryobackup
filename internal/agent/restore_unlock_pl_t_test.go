package agent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/internal/fakerestic"
	"github.com/c2tech-sys/cryobackup/internal/agent/journal"
	"github.com/c2tech-sys/cryobackup/internal/logx"
)

// PL-T T2: the unlock after a stopped restore must not lengthen the service stop.

const (
	plt2StoppingMsg = "restic unlock after the stopped restore ran; the unlock intent is kept and the next agent start checks the locks it left"
)

// plt2Run runs restoreUnlock with one intent entry and returns the restic
// commands it ran ("unlock", "list locks", ...), the log lines and the intent
// left in the journal.
func plt2Run(t *testing.T, stopping bool) (cmds []string, logs *plbCapture, intent string) {
	t.Helper()
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	fakerestic.Use(t, "backup_ok")
	out := filepath.Join(t.TempDir(), "argv.txt")
	t.Setenv(fakerestic.Out, out)
	logs = &plbCapture{}
	o := fakeOptions(t, dir)
	o.Logger = slog.New(logs)
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	entry := plfRunID + ":4242"
	a.addUnlockIntent(context.Background(), entry)
	a.mu.Lock()
	a.stopping = stopping
	a.mu.Unlock()
	a.restoreUnlock("restore-1")
	b, _ := os.ReadFile(out)
	for _, l := range strings.Split(string(b), "\n") {
		// The binary guard's "version" check runs once before the first command.
		if c := strings.TrimPrefix(l, "ARGS "); c != l && !strings.HasPrefix(c, "version") {
			cmds = append(cmds, c)
		}
	}
	v, _, err := a.jr.KVGet(context.Background(), journal.KVUnlockIntent)
	if err != nil {
		t.Fatal(err)
	}
	return cmds, logs, v
}

// The agent is stopping: "restic unlock" runs, no lock is listed or read, the
// intent entry stays for the next start, and the log says so.
func TestRestoreUnlockWhileStoppingReadsNoLocks(t *testing.T) {
	cmds, logs, intent := plt2Run(t, true)
	if len(cmds) != 1 || !strings.HasPrefix(cmds[0], "unlock") {
		t.Errorf("restic ran %q, want the unlock alone", cmds)
	}
	if want := plfRunID + ":4242"; intent != want {
		t.Errorf("unlock intent = %q, want %q kept for the next start", intent, want)
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	found := false
	for _, m := range logs.msgs {
		if m == plt2StoppingMsg {
			found = true
		}
		if strings.HasPrefix(m, "restic unlock after the stopped restore removed") || strings.HasPrefix(m, "restic unlock after the stopped restore ran and succeeded") {
			t.Errorf("a success is logged that checked nothing: %q", m)
		}
	}
	if !found {
		t.Errorf("no line %q in %q", plt2StoppingMsg, logs.msgs)
	}
	if !logx.FreeTextKept(plt2StoppingMsg) {
		t.Error("the message would be redacted by logx")
	}
}

// The restore was cancelled while the service goes on: no start is coming, so
// the check and the clearing of the intent happen now, as before.
func TestRestoreUnlockWhileRunningStillChecksAndClears(t *testing.T) {
	cmds, _, intent := plt2Run(t, false)
	if len(cmds) < 2 || !strings.HasPrefix(cmds[0], "unlock") || !strings.HasPrefix(cmds[1], "list locks") {
		t.Errorf("restic ran %q, want unlock then list locks", cmds)
	}
	if intent != "" {
		t.Errorf("unlock intent = %q, want it cleared (no lock left)", intent)
	}
}

// A restore is cancelled while the service goes on, and the stop comes while
// the unlock or the first lock read still runs: no further lock is read, and
// the intent stays for the next start.
func TestRestoreUnlockStopsReadingLocksWhenTheStopComes(t *testing.T) {
	lockA, lockB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, c := range []struct {
		during string // the command that runs when the stop comes
		want   []string
	}{
		{"unlock", []string{"unlock"}},
		{"cat", []string{"unlock", "list locks", "cat lock"}},
	} {
		t.Run(c.during, func(t *testing.T) {
			fc := newFakeConsole(t)
			dir := enroll(t, fc)
			fakerestic.Use(t, "backup_ok")
			out, gate := filepath.Join(t.TempDir(), "argv.txt"), filepath.Join(t.TempDir(), "go")
			t.Setenv(fakerestic.Out, out)
			t.Setenv(fakerestic.Gate, c.during+"|"+gate)
			t.Setenv(fakerestic.Locks, lockA+"=other-host=1,"+lockB+"=other-host=2")
			logs := &plbCapture{}
			o := fakeOptions(t, dir)
			o.Logger = slog.New(logs)
			a, err := New(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			entry := plfRunID + ":4242"
			a.addUnlockIntent(context.Background(), entry)
			argv := func() (cmds []string) {
				b, _ := os.ReadFile(out)
				for _, l := range strings.Split(string(b), "\n") {
					if s := strings.TrimPrefix(l, "ARGS "); s != l && !strings.HasPrefix(s, "version") {
						cmds = append(cmds, s)
					}
				}
				return cmds
			}
			done := make(chan struct{})
			go func() { defer close(done); a.restoreUnlock("restore-1") }()
			waitFor(t, "restic "+c.during, 30*time.Second, func() bool {
				cmds := argv()
				return len(cmds) > 0 && strings.HasPrefix(cmds[len(cmds)-1], c.during)
			})
			a.mu.Lock()
			a.stopping = true
			a.mu.Unlock()
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			<-done

			got := argv()
			if len(got) != len(c.want) {
				t.Fatalf("restic ran %q, want %q and nothing after the stop", got, c.want)
			}
			for i := range got {
				if !strings.HasPrefix(got[i], c.want[i]) {
					t.Errorf("command %d = %q, want %q", i, got[i], c.want[i])
				}
			}
			v, _, err := a.jr.KVGet(context.Background(), journal.KVUnlockIntent)
			if err != nil || v != entry {
				t.Errorf("unlock intent = %q (%v), want %q kept for the next start", v, err, entry)
			}
			if l := logs.lines(plt2StoppingMsg); len(l) != 1 {
				t.Errorf("lines %q = %q, want one", plt2StoppingMsg, l)
			}
		})
	}
}
