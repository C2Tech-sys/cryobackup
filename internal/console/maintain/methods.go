package maintain

import (
	"context"
	"io"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// Ping implements adminpath.Backend. It runs no restic: it reports the build
// version, the uptime, whether the key unwrapper has its master key and the
// result of the last call that reached the storage target.
func (w *Worker) Ping(ctx context.Context) (adminpath.PingResult, error) {
	loaded := true
	if r, ok := w.keys.(masterKeyReporter); ok {
		loaded = r.MasterKeyLoaded()
	}
	var reach *bool
	if p := w.storageOK.Load(); p != nil {
		v := *p
		reach = &v
	}
	drill := w.inDrill()
	return adminpath.PingResult{
		Version:          w.cfg.Version,
		Uptime:           w.clock().Sub(w.started),
		MasterKeyLoaded:  loaded,
		StorageReachable: reach,
		Drill:            &drill,
	}, nil
}

// readCall is the shared shape of the read-only methods: resolve and unlock the
// device, build the command, run it, translate a failed run into the admin-path
// error model. build may return an error for an option the builder rejects.
func (w *Worker) readCall(ctx context.Context, deviceID string, timeout time.Duration,
	build func(restic.Common) (restic.Command, error), onStdout func(io.Reader) error) (execResult, error) {
	return w.readCallSlot(ctx, deviceID, timeout, 0, build, onStdout)
}

// readCallSlot is readCall with a bounded wait for the concurrency slot (execSlot).
func (w *Worker) readCallSlot(ctx context.Context, deviceID string, timeout, slotWait time.Duration,
	build func(restic.Common) (restic.Command, error), onStdout func(io.Reader) error) (execResult, error) {
	t, err := w.prepare(ctx, deviceID)
	if err != nil {
		return execResult{}, err
	}
	defer t.drop()
	cmd, err := build(w.common())
	if err != nil {
		return execResult{}, adminpath.NewError(adminpath.CodeInvalidRequest, "")
	}
	res, err := w.execSlot(ctx, t, cmd, timeout, slotWait, onStdout)
	if err != nil {
		return execResult{}, err
	}
	if err := readError(ctx, res); err != nil {
		return res, err
	}
	return res, nil
}

// initCommand builds `restic init --json`. internal/restic has no Init builder
// (restic's own live test runs it as raw argv), so this assembles the one
// command it needs and validates the shared options with a real builder first,
// so a forbidden flag in Common.Extra is rejected exactly as for every other
// command.
func initCommand(c restic.Common) (restic.Command, error) {
	if _, err := restic.CatConfig(c); err != nil {
		return restic.Command{}, err
	}
	args := append([]string{"init", "--json"}, c.Extra...)
	return restic.Command{Kind: restic.KindInit, Args: args}, nil
}

// Init implements adminpath.Backend (architecture DH17). It runs `restic init`;
// if that fails for any reason it runs `cat config`, and a cat config that
// succeeds proves the repository exists and the key verifies: the result is
// success with Created false and the existing repository id. A cat config that
// reports a wrong password makes the result a wrong_password failure. Any other
// outcome returns the init run's own failure as a result (a restic run that
// reached an exit code is a result, not an error).
func (w *Worker) Init(ctx context.Context, req adminpath.InitRequest) (adminpath.InitResult, error) {
	t, err := w.prepare(ctx, req.DeviceID)
	if err != nil {
		return adminpath.InitResult{}, err
	}
	defer t.drop()
	ctx, cancel := context.WithTimeout(ctx, w.cfg.Timeouts.Init)
	defer cancel()

	cmd, err := initCommand(w.common())
	if err != nil {
		return adminpath.InitResult{}, adminpath.NewError(adminpath.CodeInvalidRequest, "")
	}
	var created restic.InitResult
	ires, err := w.exec(ctx, t, cmd, w.cfg.Timeouts.Init, func(r io.Reader) error {
		var derr error
		created, derr = restic.DecodeInit(r)
		return derr
	})
	if err != nil {
		return adminpath.InitResult{}, err
	}
	if abort := abortError(ctx, ires); abort != nil {
		return adminpath.InitResult{}, abort
	}
	if ires.Exit == 0 && ires.StdoutErr == nil && created.ID != "" {
		return adminpath.InitResult{ResultMeta: ires.meta(), RepositoryID: created.ID, Created: true}, nil
	}

	// Either init failed (most often because the repository exists) or it
	// succeeded without a readable id: cat config settles which.
	cat, cres, err := w.catConfig(ctx, t)
	if err != nil {
		return adminpath.InitResult{}, err
	}
	if abort := abortError(ctx, cres); abort != nil {
		return adminpath.InitResult{}, abort
	}
	total := ires.Elapsed + cres.Elapsed
	switch {
	case cres.Exit == 0 && cres.StdoutErr == nil && cat.ID != "":
		m := cres.meta()
		m.Elapsed = total
		return adminpath.InitResult{ResultMeta: m, RepositoryID: cat.ID, Created: ires.Exit == 0}, nil
	case cres.Exit == 12:
		m := cres.meta()
		m.Elapsed = total
		return adminpath.InitResult{ResultMeta: m}, nil
	}
	m := ires.meta()
	if ires.Exit == 0 { // init worked but nothing could read the id back
		m = cres.meta()
	}
	m.Elapsed = total
	return adminpath.InitResult{ResultMeta: m}, nil
}

// abortError reports a run that never completed (timeout, cancel) as the error
// a result-style call returns; nil when the run reached an exit code.
func abortError(ctx context.Context, r execResult) error {
	switch {
	case r.Canceled:
		if err := ctx.Err(); err != nil {
			return err
		}
		return adminpath.NewError(adminpath.CodeUnavailable, "")
	case r.TimedOut:
		return adminpath.NewError(adminpath.CodeTimeout, "")
	}
	return nil
}

// catConfig runs `restic cat config` for t and decodes the document. It runs
// with --no-lock in every mode (noLockCommon): reading the config needs no lock,
// and a lock object would be a write to the repository (the escrow check reads
// only the config; no ADR records this choice, see ADR 0036 item 9).
func (w *Worker) catConfig(ctx context.Context, t *target) (restic.Config, execResult, error) {
	cmd, err := restic.CatConfig(w.noLockCommon())
	if err != nil {
		return restic.Config{}, execResult{}, adminpath.NewError(adminpath.CodeInvalidRequest, "")
	}
	var cfg restic.Config
	res, err := w.exec(ctx, t, cmd, w.cfg.Timeouts.CatConfig, func(r io.Reader) error {
		var derr error
		cfg, derr = restic.DecodeConfig(r)
		return derr
	})
	return cfg, res, err
}

// CatConfig implements adminpath.Backend: escrow verification and the storage
// probe (architecture §4.6 C02). exit 10 is repo_missing, 12 wrong_password.
func (w *Worker) CatConfig(ctx context.Context, req adminpath.DeviceRequest) (restic.Config, error) {
	if req.DeviceID == adminpath.ProbeRepoID {
		return w.probeStorage(ctx) // the storage probe (probe.go, ADR 0017)
	}
	t, err := w.prepare(ctx, req.DeviceID)
	if err != nil {
		return restic.Config{}, err
	}
	defer t.drop()
	cfg, res, err := w.catConfig(ctx, t)
	if err != nil {
		return restic.Config{}, err
	}
	if err := readError(ctx, res); err != nil {
		return restic.Config{}, err
	}
	return cfg, nil
}

// Ls implements adminpath.Backend. It always passes a directory to restic
// ("/" for the snapshot roots; without one restic 0.19.1 walks the whole
// snapshot, architecture §13.3), cleaned (path.Clean) so that one folder has one
// name. restic prints the directory node itself before its children; that node
// is dropped so Nodes are exactly the children of Dir. restic has no paging (it
// returned 2 000 entries in one call in the P22 spike, item 7), so the worker
// reads the whole JSON stream and keeps only the window Offset..Offset+Limit
// (Limit DefaultLsLimit when zero, never above MaxLsLimit), counting every child
// into Total; Truncated says children follow the window. The order is restic's,
// the folder's tree order (sorted by name), which is the same on every call for
// one snapshot. The nodes are PATH-BEARING and are returned, never logged.
//
// ADR 0036: the run carries --no-lock and no --retry-lock in every mode, so a
// browse writes no lock object and never waits on another run's lock. A
// production worker answers a folder of a snapshot named by its full id from the
// browse cache when it holds it, and runs restic once for identical requests in
// flight (lscache_pl_l.go); a drill worker neither reads nor fills the cache.
// Memory holds the window, and, for a listing the cache may keep, every child up
// to the per-entry budget.
func (w *Worker) Ls(ctx context.Context, req adminpath.LsRequest) (adminpath.LsResult, error) {
	q := newLsQuery(req)
	t, err := w.prepare(ctx, req.DeviceID)
	if err != nil {
		return adminpath.LsResult{}, err
	}
	if c := w.lsCache; c != nil && !w.inDrill() {
		return w.lsCached(ctx, c, t, q)
	}
	defer t.drop()
	out, _, err := w.lsList(ctx, t, q, 0)
	return out, err
}

// Find implements adminpath.Backend. The total number of matches over all
// snapshots is capped at Limit (DefaultFindLimit when zero); results that lose
// all their matches to the cap are dropped.
func (w *Worker) Find(ctx context.Context, req adminpath.FindRequest) ([]restic.FindResult, error) {
	limit := req.Limit
	if limit <= 0 {
		limit = adminpath.DefaultFindLimit
	}
	if limit > adminpath.MaxFindLimit {
		limit = adminpath.MaxFindLimit
	}
	var found []restic.FindResult
	_, err := w.readCall(ctx, req.DeviceID, w.cfg.Timeouts.Find,
		func(c restic.Common) (restic.Command, error) {
			return restic.Find(restic.FindOptions{
				Common: c, Pattern: req.Pattern, IgnoreCase: req.IgnoreCase, Snapshots: req.SnapshotIDs,
			})
		},
		func(r io.Reader) error {
			var derr error
			found, derr = restic.DecodeFind(r)
			return derr
		})
	if err != nil {
		return nil, err
	}
	out := make([]restic.FindResult, 0, len(found))
	left := limit
	for _, fr := range found {
		if left <= 0 {
			break
		}
		if len(fr.Matches) > left {
			fr.Matches = fr.Matches[:left]
		}
		left -= len(fr.Matches)
		out = append(out, fr)
	}
	return out, nil
}

// Snapshots implements adminpath.Backend: every snapshot of the device repository.
func (w *Worker) Snapshots(ctx context.Context, req adminpath.DeviceRequest) ([]restic.Snapshot, error) {
	var snaps []restic.Snapshot
	_, err := w.readCall(ctx, req.DeviceID, w.cfg.Timeouts.Snapshots,
		func(c restic.Common) (restic.Command, error) { return restic.Snapshots("", c) },
		func(r io.Reader) error {
			var derr error
			snaps, derr = restic.DecodeSnapshots(r)
			return derr
		})
	if err != nil {
		return nil, err
	}
	if snaps == nil {
		snaps = []restic.Snapshot{}
	}
	return snaps, nil
}

// Stats implements adminpath.Backend: `restic stats --json --mode <mode>`. Mode
// raw-data feeds usage_samples (architecture §7.3 step 8); "debug" is not
// accepted (internal/restic does not offer it).
func (w *Worker) Stats(ctx context.Context, req adminpath.StatsRequest) (restic.StatsResult, error) {
	return w.statsSlot(ctx, req, 0)
}

// statsSlot is Stats with a bounded wait for the concurrency slot (execSlot).
// Timeouts.Stats starts when the slot is held, so a wait never shortens the run.
func (w *Worker) statsSlot(ctx context.Context, req adminpath.StatsRequest, slotWait time.Duration) (restic.StatsResult, error) {
	var stats restic.StatsResult
	_, err := w.readCallSlot(ctx, req.DeviceID, w.cfg.Timeouts.Stats, slotWait,
		func(c restic.Common) (restic.Command, error) { return restic.Stats(req.Mode, "", c) },
		func(r io.Reader) error {
			var derr error
			stats, derr = restic.DecodeStats(r)
			return derr
		})
	if err != nil {
		return restic.StatsResult{}, err
	}
	return stats, nil
}

// Forget implements adminpath.Backend (architecture §7.3 steps 3-4; ADR 0034).
// DryRun runs `forget --dry-run` only and records nothing. Otherwise the call
// is the scheduler's own guarded sequence (retention.go, forgetIn): the dry
// run, the safety guard, and only then the real forget (never --prune), one
// runs row of kind forget, trigger manual. A guard refusal is a result with
// Outcome failed and ErrorClass guard_refused, and nothing is removed. Exit 11
// is a result with Outcome deferred (adminpath doc, "Deferral is not an
// error"); exit 3 is partial. A worker in drill mode refuses before anything
// runs (drill.go also refuses on the socket). Like Prune and Check it goes
// through openRPCSession: step 0 (store.MaintainableWhere) refuses a device that
// is retired, purging, disabled, of an archived customer or unconfirmed with
// adminpath.CodeNotApplicable before any restic call, and the per-device lease is
// taken (adminpath.CodeBusy while another holder has it).
func (w *Worker) Forget(ctx context.Context, req adminpath.ForgetRequest) (adminpath.ForgetResult, error) {
	if w.inDrill() {
		return adminpath.ForgetResult{}, w.drillRefused(adminpath.MethodForget)
	}
	s, ctx, err := w.openRPCSession(ctx, req.DeviceID)
	if err != nil {
		return adminpath.ForgetResult{}, err
	}
	defer s.close()
	if req.DryRun {
		return w.forgetDryIn(ctx, s, req)
	}
	res, o := w.forgetIn(ctx, s, req, triggerManual)
	if o.err != nil {
		return adminpath.ForgetResult{}, o.err
	}
	if o.mayLock && ctx.Err() == nil {
		w.unlockIn(ctx, s, triggerManual)
	}
	return res, nil
}

// Prune implements adminpath.Backend (architecture §7.3 step 5): `restic prune`,
// no JSON, the summary numbers parsed (restic.ParsePruneText), exit 0 success.
// A real prune is one runs row of kind prune, trigger manual; a dry run records
// nothing. Refused in drill mode.
func (w *Worker) Prune(ctx context.Context, req adminpath.PruneRequest) (adminpath.PruneResult, error) {
	if w.inDrill() {
		return adminpath.PruneResult{}, w.drillRefused(adminpath.MethodPrune)
	}
	s, ctx, err := w.openRPCSession(ctx, req.DeviceID)
	if err != nil {
		return adminpath.PruneResult{}, err
	}
	defer s.close()
	res, o := w.pruneIn(ctx, s, req, triggerManual)
	if o.err != nil {
		return adminpath.PruneResult{}, o.err
	}
	if o.mayLock && ctx.Err() == nil {
		w.unlockIn(ctx, s, triggerManual)
	}
	return res, nil
}

// Check implements adminpath.Backend (architecture §7.3 step 6): `restic check
// --json`; num_errors or broken packs make the result failed with the counts.
// suggest_repair_index and suggest_prune are reported, never acted on. One runs
// row of kind check, trigger manual. Refused in drill mode.
func (w *Worker) Check(ctx context.Context, req adminpath.CheckRequest) (adminpath.CheckResult, error) {
	if w.inDrill() {
		return adminpath.CheckResult{}, w.drillRefused(adminpath.MethodCheck)
	}
	s, ctx, err := w.openRPCSession(ctx, req.DeviceID)
	if err != nil {
		return adminpath.CheckResult{}, err
	}
	defer s.close()
	res, o := w.checkIn(ctx, s, req, triggerManual)
	if o.err != nil {
		return adminpath.CheckResult{}, o.err
	}
	if o.mayLock && ctx.Err() == nil {
		w.unlockIn(ctx, s, triggerManual)
	}
	return res, nil
}
