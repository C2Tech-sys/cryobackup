package maintain

import (
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// PL-L item 6: a self-backup run that restic ended with exit 130 (interrupted by a signal) was
// classed by its stderr, usually network; one that failed because the worker was stopping too.
// Both are SelfClassInterrupted now; a real failure keeps its class.

// TestPLLSelfClassExit130IsInterrupted: selfClass maps exit 130 to interrupted whatever the stderr
// class. Without the change: network, tls, unknown.
func TestPLLSelfClassExit130IsInterrupted(t *testing.T) {
	for _, stderr := range []restic.ErrorClass{restic.ClassNetwork, restic.ClassTLS, ""} {
		r := execResult{procResult: procResult{Exit: 130, Stderr: stderr}, Result: restic.Map(restic.KindBackup, 130, restic.Evidence{Stderr: stderr})}
		if got := selfClass(r); got != SelfClassInterrupted {
			t.Errorf("exit 130 with stderr class %q: class %q, want %q", stderr, got, SelfClassInterrupted)
		}
	}
	r := execResult{procResult: procResult{Exit: 1, Stderr: restic.ClassNetwork}, Result: restic.Map(restic.KindBackup, 1, restic.Evidence{Stderr: restic.ClassNetwork})}
	if got := selfClass(r); got != string(restic.ClassNetwork) {
		t.Errorf("exit 1 network: class %q, want network", got)
	}
}

// TestPLLSelfRunEndedByTheStopIsInterrupted: through selfExec, a run that exits 1 with a network
// stderr is network while the worker runs and interrupted while it stops; exit 130 is interrupted
// either way; a wrong password stays wrong_password while stopping (a fact of its own).
func TestPLLSelfRunEndedByTheStopIsInterrupted(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "cat", Exit: 1, Stderr: "inline:Fatal: connection reset by peer\n"}}, nil)
	tg := &target{dev: store.Device{ID: selfRepoLabel}, env: restic.Env{
		Repository: "rclone:admin:test-bucket/self", Password: testPassword, NoCache: true, TempDir: e.w.tmpDir(),
	}}
	cmd, err := restic.CatConfig(e.w.common())
	if err != nil {
		t.Fatal(err)
	}
	class := func() string {
		t.Helper()
		_, c := e.w.selfExec(e.ctx, tg, cmd, time.Minute, nil, nil)
		return c
	}
	if got := class(); got != string(restic.ClassNetwork) {
		t.Fatalf("running worker, exit 1 network: class %q, want network", got)
	}
	e.w.stopping.Store(true)
	if got := class(); got != SelfClassInterrupted {
		t.Fatalf("stopping worker, exit 1 network: class %q, want %q", got, SelfClassInterrupted)
	}
	e.scenario([]fakeRule{{Cmd: "cat", Exit: 12, Stderr: "inline:Fatal: wrong password or no key found\n"}})
	if got := class(); got != string(restic.ClassWrongPassword) {
		t.Fatalf("stopping worker, exit 12: class %q, want wrong_password", got)
	}
	e.w.stopping.Store(false)
	e.scenario([]fakeRule{{Cmd: "cat", Exit: 130, Stderr: "inline:Fatal: connection reset by peer\n"}})
	if got := class(); got != SelfClassInterrupted {
		t.Fatalf("running worker, exit 130: class %q, want %q", got, SelfClassInterrupted)
	}
}
