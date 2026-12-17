package supervisor

import (
	"context"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// PL-F item 1: the progress the heartbeat reads (Progress) belongs to the
// backup or restore in progress. A side run of the same supervisor (the
// start-up "restic unlock", the snapshot-list upload) that ends while the
// backup is still running must not hide it.
func TestProgressSurvivesSideRuns(t *testing.T) {
	sides := map[restic.Kind]func() (restic.Command, error){
		restic.KindUnlock:    func() (restic.Command, error) { return restic.Unlock(false, restic.Common{}) },
		restic.KindSnapshots: func() (restic.Command, error) { return restic.Snapshots("dev1", restic.Common{}) },
	}
	for kind, build := range sides {
		t.Run(string(kind), func(t *testing.T) {
			spec := fakeSpec(t, "hang_graceful", restic.KindBackup)
			spec.ProgressInterval = 20 * time.Millisecond
			spec.CancelGrace = 3 * time.Second
			sup := verified(t, spec)
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = sup.Run(ctx, spec)
			}()
			deadline := time.Now().Add(20 * time.Second)
			for {
				// Progress is "ok" as soon as the child runs, before its first status line is read:
				// wait for that line, or a loaded PC compares against an empty progress.
				if p, ok := sup.Progress(); ok && p.FilesDone == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the backup never published progress")
				}
				time.Sleep(10 * time.Millisecond)
			}

			cmd, err := build()
			if err != nil {
				t.Fatal(err)
			}
			side := spec
			side.Command, side.RunLogPath, side.OnProgress = cmd, "", nil
			res, err := sup.Run(context.Background(), side)
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("side run %s: err %v exit %d", kind, err, res.ExitCode)
			}
			if p, ok := sup.Progress(); !ok || p.FilesDone != 1 {
				t.Errorf("after the %s run ended, Progress = %+v, %v: the running backup's progress is hidden", kind, p, ok)
			}

			cancel(ErrCancelled)
			<-done
			if _, ok := sup.Progress(); ok {
				t.Error("Progress still reports a run after the backup ended")
			}
		})
	}
}

// PL-F item 6: Result.Killed says the supervisor ended the child by force (so
// restic could not remove its lock); a child that honoured the interrupt was
// not killed.
func TestKilledOnlyWhenTerminated(t *testing.T) {
	t.Run("ignores the interrupt: killed after the grace", func(t *testing.T) {
		spec := fakeSpec(t, "hang_ignore", restic.KindBackup)
		spec.CancelGrace = 300 * time.Millisecond
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		cancelWhenReady(&spec, cancel, ErrServiceStop)
		res, err := verified(t, spec).Run(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Killed || res.CancelMode != CancelTerminated {
			t.Fatalf("killed %v mode %q, want killed/terminated", res.Killed, res.CancelMode)
		}
	})
	t.Run("ends on its own: not killed", func(t *testing.T) {
		spec := fakeSpec(t, "backup_ok", restic.KindBackup)
		res, err := verified(t, spec).Run(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		if res.Killed {
			t.Fatal("a child that exited on its own is reported killed")
		}
	})
}

// PL-F fix 1, F1(a): the grace runs out, but by the time the termination is
// sent the child has already exited on its own after honouring the interrupt.
// It was not killed: Killed is false, the stop was graceful, and its own exit
// (130) is reported.
func TestTerminationAfterTheChildExitedIsNotAKill(t *testing.T) {
	spec := fakeSpec(t, "hang_graceful", restic.KindBackup)
	spec.CancelGrace = time.Millisecond
	testHookBeforeTerminate = func() { time.Sleep(1500 * time.Millisecond) } // the child exits 130 meanwhile
	defer func() { testHookBeforeTerminate = nil }()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cancelWhenReady(&spec, cancel, ErrServiceStop)
	res, err := verified(t, spec).Run(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if res.Killed || res.CancelMode != CancelGraceful || res.ExitCode != 130 || res.Restic.Outcome != restic.OutcomeInterrupted {
		t.Fatalf("killed %v mode %q exit %d outcome %s: a child that had exited before the termination was not killed",
			res.Killed, res.CancelMode, res.ExitCode, res.Restic.Outcome)
	}
}

// The termination ends a child that is still running: killed, and the stop
// still maps to 130.
func TestTerminationOfARunningChildIsAKill(t *testing.T) {
	spec := fakeSpec(t, "hang_graceful", restic.KindBackup)
	testHookNoInterrupt.Store(true)
	defer testHookNoInterrupt.Store(false)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	cancelWhenReady(&spec, cancel, ErrServiceStop)
	sup := verified(t, spec)
	res, err := sup.Run(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Killed || res.CancelMode != CancelTerminated || res.ExitCode != 130 || res.Restic.Outcome != restic.OutcomeInterrupted {
		t.Fatalf("killed %v mode %q exit %d outcome %s, want killed/terminated/130/interrupted", res.Killed, res.CancelMode, res.ExitCode, res.Restic.Outcome)
	}
	if res.PID == 0 {
		t.Error("Result.PID is not set")
	}
	if len(sup.RunningPIDs()) != 0 {
		t.Errorf("RunningPIDs = %v after the run ended", sup.RunningPIDs())
	}
}
