package maintain

import "context"

// The stop mask beyond dumps (PL-L item 4, PL-I verifier LOW-2). PL-I made a dump that ends while
// the worker is stopping say nothing about the storage (execHeld, noteStorage). Two other runs end
// the same way and still logged "restic could not reach the storage" and turned the last storage
// result to unreachable when their restic exited 1 with a dying restic's stderr:
//
//   - an ls: the browse (Worker.Ls) and a download's lookup of its selections (lookupSelections).
//     execHeld masks every run of restic.KindLs while the worker is stopping, as for KindDump;
//   - the idle watchdog's background `restic unlock` after a stalled dump (dumpIdleStopped), which
//     Drain cancels when its wait runs out. An unlock is not masked by its Kind, because the
//     scheduler's unlock step and Drain's own unlock of cut downloads are real storage calls; the
//     watchdog marks its run's context instead (withStopEnds).
//
// A run that fails while the worker is running is logged and noted as before.

// stopEndsKey marks a context whose restic runs the worker's stop ends.
type stopEndsKey struct{}

// withStopEnds marks ctx: a run under it that fails while the worker is stopping is no verdict on
// the storage.
func withStopEnds(ctx context.Context) context.Context {
	return context.WithValue(ctx, stopEndsKey{}, true)
}

// stopEndsRun reports whether ctx was marked by withStopEnds.
func stopEndsRun(ctx context.Context) bool {
	v, _ := ctx.Value(stopEndsKey{}).(bool)
	return v
}
