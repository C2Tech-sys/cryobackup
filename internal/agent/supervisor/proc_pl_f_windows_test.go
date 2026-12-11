//go:build windows

package supervisor

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// PL-F item 6: in service mode (Spec.NoWindow) a stop first asks restic to
// exit (CTRL_BREAK_EVENT to its own process group) and kills it only when it
// does not exit within the grace. Before PL-F a service-mode child got its own
// console (CREATE_NO_WINDOW), the interrupt could not reach it, and every stop
// was a kill that left restic's lock in the repository.
func TestServiceModeStopIsGraceful(t *testing.T) {
	spec := fakeSpec(t, "hang_graceful", restic.KindBackup)
	spec.NoWindow = true
	spec.CancelGrace = 5 * time.Second
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cancelWhenReady(&spec, cancel, ErrServiceStop)
	res, err := verified(t, spec).Run(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if res.CancelMode != CancelGraceful || res.Killed {
		t.Fatalf("mode %q killed %v: a service-mode child that honours CTRL_BREAK must exit by itself", res.CancelMode, res.Killed)
	}
	if res.ExitCode != 130 || res.Restic.Outcome != restic.OutcomeInterrupted {
		t.Fatalf("exit %d outcome %s, want 130 interrupted", res.ExitCode, res.Restic.Outcome)
	}
}

// A service-mode child that ignores CTRL_BREAK is killed after the grace, and
// the result says so.
func TestServiceModeIgnoredInterruptIsKilledAfterTheGrace(t *testing.T) {
	spec := fakeSpec(t, "hang_ignore", restic.KindBackup)
	spec.NoWindow = true
	spec.CancelGrace = 500 * time.Millisecond
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cancelWhenReady(&spec, cancel, ErrServiceStop)
	start := time.Now()
	res, err := verified(t, spec).Run(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if res.CancelMode != CancelTerminated || !res.Killed {
		t.Fatalf("mode %q killed %v, want terminated and killed", res.CancelMode, res.Killed)
	}
	if took := time.Since(start); took < spec.CancelGrace {
		t.Errorf("killed after %s, before the %s grace: the interrupt was not given its chance", took, spec.CancelGrace)
	}
}

// plfDetachedHelper turns the test binary into a process without any console
// (DETACHED_PROCESS), as a Windows service is, that runs one service-mode
// stop and writes what happened to the file it names.
const plfDetachedHelper = "CRYO_PLF_DETACHED_OUT"

// TestPLFDetachedHelper is the helper's body; it does nothing in a normal run.
func TestPLFDetachedHelper(t *testing.T) {
	out := os.Getenv(plfDetachedHelper)
	if out == "" {
		t.Skip("helper process only")
	}
	hadConsole := consoleWindowOrAttached()
	spec := fakeSpec(t, "hang_graceful", restic.KindBackup)
	spec.NoWindow = true
	spec.CancelGrace = 5 * time.Second
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cancelWhenReady(&spec, cancel, ErrServiceStop)
	res, err := verified(t, spec).Run(ctx, spec)
	rep := map[string]any{"had_console": hadConsole, "mode": res.CancelMode, "killed": res.Killed, "exit": res.ExitCode}
	if err != nil {
		rep["err"] = err.Error()
	}
	b, _ := json.Marshal(rep)
	if err := os.WriteFile(out, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// consoleWindowOrAttached reports whether this process is attached to a
// console (GetConsoleProcessList counts at least this process).
func consoleWindowOrAttached() bool {
	var pids [4]uint32
	n, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList").Call(
		uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	return n != 0
}

// The service case itself: a process with no console at all. The supervisor
// gives the process a console without a window, the child shares it, and the
// stop is graceful.
func TestServiceModeWithoutAnyConsoleIsGraceful(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "helper.json")
	cmd := exec.Command(exe, "-test.run=^TestPLFDetachedHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), plfDetachedHelper+"="+out)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("helper: %v\n%s", err, b)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the helper wrote no report: %v", err)
	}
	var rep struct {
		HadConsole bool   `json:"had_console"`
		Mode       string `json:"mode"`
		Killed     bool   `json:"killed"`
		Exit       int    `json:"exit"`
		Err        string `json:"err"`
	}
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	t.Logf("helper: %s", b)
	if rep.HadConsole {
		t.Fatal("the helper had a console: it does not stand for a service")
	}
	if rep.Err != "" || rep.Mode != CancelGraceful || rep.Killed || rep.Exit != 130 {
		t.Fatalf("helper report %+v: a service-mode stop in a process without a console must be graceful", rep)
	}
}
