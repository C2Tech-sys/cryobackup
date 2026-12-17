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
	"github.com/c2tech-sys/cryobackup/internal/agent/supervisor"
	"github.com/c2tech-sys/cryobackup/internal/logx"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// PL-T T6: a service stop during the snapshot listing that follows a backup is not a storage
// problem.

const (
	pltSnapCut  = "snapshot list was cut short by the service stop"
	pltSnapWarn = "snapshot list could not be read"
)

func (c *plbCapture) lines(prefix string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, l := range c.text {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}

func TestSnapshotListMessagesSurviveRedaction(t *testing.T) {
	for _, m := range []string{pltSnapCut, pltSnapWarn} {
		if !logx.FreeTextKept(m) {
			t.Errorf("log message %q would be redacted by logx", m)
		}
	}
}

// The stop cuts the "restic snapshots" that follows a successful backup: an INFO line with
// class interrupted, no WARN.
func TestServiceStopDuringTheSnapshotListIsNotAStorageWarning(t *testing.T) {
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	fakerestic.Use(t, "backup_ok")
	t.Setenv(fakerestic.Snapshots, "hang")
	out := filepath.Join(t.TempDir(), "argv.txt")
	t.Setenv(fakerestic.Out, out)
	o := fakeOptions(t, dir)
	cap := &plbCapture{}
	o.Logger = slog.New(cap)
	r := start(t, o)
	waitFor(t, "restic snapshots to be running", 30*time.Second, func() bool {
		b, _ := os.ReadFile(out)
		return strings.Contains(string(b), "ARGS snapshots") && len(r.a.sup.RunningPIDs()) > 0
	})
	r.stop()

	if got := cap.lines(pltSnapCut); len(got) != 1 || !strings.Contains(got[0], "class=interrupted") {
		t.Errorf("the stop's line = %q, want exactly one with class=interrupted", got)
	}
	if got := cap.lines(pltSnapWarn); len(got) != 0 {
		t.Errorf("a stop was logged as a storage problem: %q", got)
	}
}

// Every other failure keeps the WARN, and its class is never empty.
func TestSnapshotListFailureKeepsTheWarningWithAClass(t *testing.T) {
	for _, c := range []struct {
		name      string
		mode      string
		badBinary bool
		stopping  bool
		wantClass string
	}{
		{"restic could not reach the gateway", "fail", false, false, "class=network"},
		{"restic failed and said nothing", "fail_quiet", false, false, "class=" + string(restic.ClassUnknown)},
		{"the supervisor could not run restic", "", true, false, "class=" + string(restic.ClassInternal)},
		// A missing binary is a failure of its own, also when the agent happens to be stopping.
		{"the supervisor could not run restic while stopping", "", true, true, "class=" + string(restic.ClassInternal)},
	} {
		t.Run(c.name, func(t *testing.T) {
			fc := newFakeConsole(t)
			dir := enroll(t, fc)
			fakerestic.Use(t, "backup_ok")
			t.Setenv(fakerestic.Snapshots, c.mode)
			o := fakeOptions(t, dir)
			cap := &plbCapture{}
			o.Logger = slog.New(cap)
			a, err := New(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			cmd, err := restic.Backup(restic.BackupOptions{Host: testDeviceID, Roots: []string{`C:\fixture\tree`}})
			if err != nil {
				t.Fatal(err)
			}
			spec, err := a.baseSpec(cmd)
			if err != nil {
				t.Fatal(err)
			}
			if c.badBinary {
				spec.Binary = filepath.Join(t.TempDir(), "no-such-restic.exe")
			}
			a.mu.Lock()
			a.stopping = c.stopping
			a.mu.Unlock()
			a.uploadSnapshots(context.Background(), plfRunID, spec)
			got := cap.lines(pltSnapWarn)
			if len(got) != 1 || !strings.HasSuffix(got[0], " "+c.wantClass) {
				t.Errorf("WARN lines = %q, want one with %s", got, c.wantClass)
			}
			if cut := cap.lines(pltSnapCut); len(cut) != 0 {
				t.Errorf("a failure that no stop caused was logged as a stop: %q", cut)
			}
		})
	}
}

// A stop that arrives before the child exists (the supervisor's ErrCancelledBeforeStart) is the
// same stop.
func TestServiceStopBeforeTheSnapshotListStartsIsNotAStorageWarning(t *testing.T) {
	fc := newFakeConsole(t)
	dir := enroll(t, fc)
	fakerestic.Use(t, "backup_ok")
	o := fakeOptions(t, dir)
	cap := &plbCapture{}
	o.Logger = slog.New(cap)
	a, err := New(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	cmd, err := restic.Backup(restic.BackupOptions{Host: testDeviceID, Roots: []string{`C:\fixture\tree`}})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := a.baseSpec(cmd)
	if err != nil {
		t.Fatal(err)
	}
	a.sup = supervisor.New() // has not verified the binary: the stop reaches the check
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(supervisor.ErrServiceStop)
	a.uploadSnapshots(ctx, plfRunID, spec)
	if got := cap.lines(pltSnapCut); len(got) != 1 || !strings.Contains(got[0], "class=interrupted") {
		t.Errorf("the stop's line = %q, want exactly one with class=interrupted", got)
	}
	if got := cap.lines(pltSnapWarn); len(got) != 0 {
		t.Errorf("a stop was logged as a storage problem: %q", got)
	}
}
