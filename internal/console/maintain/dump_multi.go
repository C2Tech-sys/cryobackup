package maintain

import (
	"archive/tar"
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// The download (ADR 0028, completing ADR 0008). One request names one snapshot
// path or up to adminpath.MaxDumpPaths of them (a single path is built exactly
// as a list of one, see dump.go); the worker streams them as ONE zip into the
// admin-path response, one restic run per path, one run at a time, with
// nothing on disk and constant memory:
//
//   - a file is `restic dump <snap> <file>`: its raw bytes become one entry;
//   - a folder is `restic dump -a tar <snap> <folder>`, read with archive/tar
//     (PAX records included) and written entry by entry into the same zip.
//
// What restic 0.19.1 does was proven by the P22 spike (item 6): one path per
// call; `-a` is ignored for a file; tar entries carry the full snapshot path
// without the leading "/"; the dumped folder has no entry of its own; a
// junction comes out as a symlink; a cut stream is a detectably truncated tar.
// So the worker renames every entry relative to the selected item's parent,
// writes the folder's own entry itself (an empty folder would otherwise
// vanish), leaves symlinks, junctions, hard links and devices out and counts
// them (a final CRYOBACKUP-SKIPPED.txt that names no file, and
// DumpResult.Skipped for the download's record), and refuses the whole
// download if any entry name could escape the folder it is extracted to
// (zip-slip) or would extract on Windows under another name.
//
// The zip's central directory is written only after every restic run exited 0
// and every tar ended cleanly. Anything else returns an error before it, so the
// bytes already sent never form a readable archive, and the console aborts its
// HTTP response (adminpath trailer).

// DumpIdleLimit is how long a dump's restic child may go without sending a byte
// before the worker stops it (idle watchdog). With its storage gone, restic
// 0.19.1 does not exit: it retried for more than 20 minutes in the P22 spike
// (item 6, gateway killed), and an object-storage outage behind a live rclone
// was not tested, so without a limit a download would hang for the whole
// stream timeout (Timeouts.Dump, about 12 hours). The limit must also cover
// restic's silent start, when it reads every index file without a cache (ADR
// 0008) before the first byte: one cold `ls` of one folder took up to 62 s in
// the spike (item 7, local disk, loaded workstation; object storage not
// measured), and a dump pays the same start. Five minutes is about five times
// that worst start and a quarter of restic's observed retry span. The clock
// runs only while the worker waits for restic, never while it waits for the
// technician's browser to take the bytes (a slow download is not a stall).
const DumpIdleLimit = 5 * time.Minute

// dumpIdleOverride, when above zero, replaces DumpIdleLimit (nanoseconds; the
// tests shorten the limit). Atomic: a download runs on the admin-path server's
// goroutines.
var dumpIdleOverride atomic.Int64

// dumpIdleLimit is the idle limit in force.
func dumpIdleLimit() time.Duration {
	if n := dumpIdleOverride.Load(); n > 0 {
		return time.Duration(n)
	}
	return DumpIdleLimit
}

// skippedEntryName is the last entry of a several-paths zip when anything was
// left out: counts by type, never a name.
const skippedEntryName = "CRYOBACKUP-SKIPPED.txt"

// Reasons a dump run is cancelled by the worker itself (context causes).
var (
	errDumpIdle   = errors.New("maintain: restic sent no data within the idle limit")
	errUnsafeName = errors.New("maintain: an archive entry name could escape its folder")
	errDestFailed = errors.New("maintain: the stream destination failed")
	errShutdown   = errors.New("maintain: the worker is shutting down")
)

// skippedLines are the lines of CRYOBACKUP-SKIPPED.txt, in order, with the
// words it uses for each kind left out.
func skippedLines(s adminpath.DumpSkipped) []skippedLine {
	return []skippedLine{
		{"symbolic links and junctions", s.Symlinks},
		{"hard links", s.HardLinks},
		{"devices", s.Devices},
		{"named pipes", s.Pipes},
		{"sockets", s.Sockets},
		{"other special entries", s.Other},
	}
}

// skippedLine is one kind's line of CRYOBACKUP-SKIPPED.txt.
type skippedLine struct {
	label string
	n     int
}

// nodeSkipKind is the skip kind (adminpath.Skip*) of a restic node type; ""
// for a file or a folder, which are streamed.
func nodeSkipKind(typ string) string {
	switch typ {
	case "file", "dir":
		return ""
	case "symlink":
		return adminpath.SkipSymlink
	case "dev", "chardev":
		return adminpath.SkipDevice
	case "fifo":
		return adminpath.SkipPipe
	case "socket":
		return adminpath.SkipSocket
	}
	return adminpath.SkipOther
}

// tarSkipKind is the skip kind (adminpath.Skip*) of a tar entry type that is
// not a regular file or a directory.
func tarSkipKind(flag byte) string {
	switch flag {
	case tar.TypeSymlink:
		return adminpath.SkipSymlink
	case tar.TypeLink:
		return adminpath.SkipHardLink
	case tar.TypeChar, tar.TypeBlock:
		return adminpath.SkipDevice
	case tar.TypeFifo:
		return adminpath.SkipPipe
	}
	return adminpath.SkipOther
}

// selection is one top-level item of a download.
//
// PATH-BEARING: path and name are file names; never log them.
type selection struct {
	path  string // clean absolute snapshot path
	name  string // its top-level entry name in the zip; "" for the snapshot root
	typ   string // restic node type from the parent's listing; "" until found
	root  bool   // the snapshot root ("/"): a folder with no name and no entry of its own
	mtime time.Time
}

// dumpMulti streams sels of snapshot snapID as one zip into dst (see the file
// comment). ctx already carries the dump timeout and t the unlocked
// repository; the caller holds the stream slot.
func (w *Worker) dumpMulti(ctx context.Context, t *target, snapID string, sels []*selection, dst io.Writer) (_ adminpath.DumpResult, derr error) {
	ctx, fl := w.dumpBegin(ctx, t.dev.ID)
	defer func() { w.dumpEnd(fl, derr) }()
	snapID, elapsed, err := w.lookupSelections(ctx, t, snapID, sels)
	if err != nil {
		return adminpath.DumpResult{}, err
	}
	if !nameSelections(sels) {
		return adminpath.DumpResult{}, w.unsafeNameErr(t)
	}

	streamCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	out := &cancelWriter{w: dst, cancel: func() { stop(errDestFailed) }}
	b := &zipBuilder{zw: zip.NewWriter(out)}
	for _, s := range sels {
		if kind := nodeSkipKind(s.typ); kind != "" {
			b.skipped.Add(kind)
			continue
		}
		var (
			cmd     restic.Command
			berr    error
			consume func(io.Reader) error
		)
		if s.typ == "dir" {
			if !s.root {
				if err := b.dir(s.name, s.mtime); err != nil {
					return adminpath.DumpResult{}, w.streamErr(ctx)
				}
			}
			cmd, berr = restic.DumpTarStdout(snapID, s.path, w.common())
			sel := s
			consume = func(r io.Reader) error { return b.addTar(r, sel) }
		} else {
			fw, err := b.file(s.name, s.mtime)
			if err != nil {
				return adminpath.DumpResult{}, w.streamErr(ctx)
			}
			cmd, berr = restic.DumpFileStdout(snapID, s.path, w.common())
			consume = func(r io.Reader) error { _, cerr := io.Copy(fw, r); return cerr }
		}
		if berr != nil {
			return adminpath.DumpResult{}, adminpath.NewError(adminpath.CodeInvalidRequest, "")
		}
		res, err := w.dumpRun(streamCtx, t, cmd, out, consume)
		elapsed += res.Elapsed
		if err != nil {
			return adminpath.DumpResult{}, err
		}
	}
	// Every run exited 0 and every tar ended cleanly: only now does the
	// archive get its central directory.
	if err := b.finish(w.clock().UTC()); err != nil {
		return adminpath.DumpResult{}, w.streamErr(ctx)
	}
	return adminpath.DumpResult{ResultMeta: okMeta(elapsed), Skipped: b.skipped}, nil
}

// lookupSelections fills each selection's node type and mtime from one `ls`
// of its parent folder (one restic run per distinct parent, in the order the
// parents first appear), so the worker never trusts the caller about what a
// path is. It returns the snapshot id every later run must use: the full id
// restic reported, so a "latest" that moves during a long download (a backup
// landing) cannot mix two snapshots into one zip. A selection that is not in
// the snapshot is not_found, before any byte is streamed. The snapshot root is
// a folder by definition and is not looked up (its one restic run then uses
// snapID as given).
func (w *Worker) lookupSelections(ctx context.Context, t *target, snapID string, sels []*selection) (string, time.Duration, error) {
	var parents []string
	byParent := map[string]map[string]*selection{}
	for _, s := range sels {
		if s.root {
			continue
		}
		p := path.Dir(s.path)
		if byParent[p] == nil {
			byParent[p] = map[string]*selection{}
			parents = append(parents, p)
		}
		byParent[p][s.path] = s
	}
	var elapsed time.Duration
	for _, parent := range parents {
		want := byParent[parent]
		cmd, err := restic.Ls(snapID, parent, w.common())
		if err != nil {
			return "", elapsed, adminpath.NewError(adminpath.CodeInvalidRequest, "")
		}
		resolved := ""
		res, err := w.exec(ctx, t, cmd, w.cfg.Timeouts.Ls, func(r io.Reader) error {
			dec := restic.NewDecoder(r)
			for {
				msg, derr := dec.Next()
				if derr != nil {
					if errors.Is(derr, io.EOF) {
						return nil
					}
					return derr
				}
				switch m := msg.(type) {
				case restic.LsSnapshot:
					resolved = m.ID
				case restic.Node:
					if s := want[m.Path]; s != nil && s.typ == "" {
						s.typ, s.mtime = m.Type, m.Mtime
						if s.typ == "" {
							s.typ = "other"
						}
					}
				}
			}
		})
		if err != nil {
			return "", elapsed, err
		}
		elapsed += res.Elapsed
		if err := readError(ctx, res); err != nil {
			if w.shuttingDown() && endedByStderr(err) {
				// Ended by the worker's stop, as a dump would be (dumpRun): unavailable, never the
				// storage class of a dying restic's stderr (PL-L).
				return "", elapsed, adminpath.NewError(adminpath.CodeUnavailable, "")
			}
			return "", elapsed, err
		}
		if resolved != "" {
			if _, err := restic.Ls(resolved, "/", restic.Common{}); err == nil {
				snapID = resolved
			}
		}
	}
	for _, s := range sels {
		if s.typ == "" {
			return "", elapsed, adminpath.NewError(adminpath.CodeNotFound, "")
		}
	}
	return snapID, elapsed, nil
}

// nameSelections gives each selection its top-level entry name: its base name,
// with " (2)", " (3)", ... before the extension when an earlier selection (or
// the skipped-entries file) already holds that name, compared without case as
// Windows would on extraction. It reports false when a base name is not a safe
// entry name.
func nameSelections(sels []*selection) bool {
	used := map[string]bool{strings.ToLower(skippedEntryName): true}
	for _, s := range sels {
		if s.root {
			continue // no name: its entries keep their snapshot paths
		}
		base := path.Base(s.path)
		if !safeEntryName(base) {
			return false
		}
		name := base
		for n := 2; used[strings.ToLower(name)]; n++ {
			name = numbered(base, n, s.typ != "dir")
		}
		used[strings.ToLower(name)] = true
		s.name = name
	}
	return true
}

// numbered is base with " (n)" added: before the extension of a file whose
// name has one ("report (2).txt"), else at the end ("Documents (2)").
func numbered(base string, n int, isFile bool) string {
	suffix := fmt.Sprintf(" (%d)", n)
	if ext := path.Ext(base); isFile && ext != "" && ext != base {
		return strings.TrimSuffix(base, ext) + suffix + ext
	}
	return base + suffix
}

// safeEntryName is the zip-slip guard: a name is safe when it is relative, is
// already clean (no empty, "." or ".." component, no trailing "/"), and holds
// no control character, backslash or colon, so no extractor on Windows or
// Linux can read it as an absolute path, a drive ("C:"), an alternate data
// stream or a step up out of the folder it extracts into.
//
// It also refuses a component that Windows would not extract under the same
// name: one that ends in "." or " " (Win32 strips them, so "a." lands on "a"),
// and a reserved device name (windowsReservedName: "NUL.txt" opens the null
// device). No Windows file name holds any of these, so nothing a Windows
// snapshot holds is refused, and a name that would extract as something else
// refuses the whole download instead of landing somewhere unexpected (the
// agent applies the same rule to restore paths, internal/api).
func safeEntryName(name string) bool {
	if name == "" || name[0] == '/' || path.Clean(name) != name {
		return false
	}
	for _, c := range strings.Split(name, "/") {
		if c == "" || c == "." || c == ".." {
			return false
		}
		if last := c[len(c)-1]; last == '.' || last == ' ' {
			return false
		}
		if windowsReservedName(c) {
			return false
		}
	}
	for i := 0; i < len(name); i++ {
		if b := name[i]; b < 0x20 || b == 0x7f || b == '\\' || b == ':' {
			return false
		}
	}
	return true
}

// windowsReservedName reports whether Win32 treats name as a device: CON, PRN,
// AUX, NUL, CONIN$, CONOUT$, COM0 to COM9 and LPT0 to LPT9, the last two also
// with the superscript digits ¹ ² ³, in any ASCII case, alone or with any
// extension ("con.txt", "NUL.tar.gz"), and with spaces before the first dot
// ("CON .txt"), which Win32 ignores. Only ASCII letters are folded, so a
// non-ASCII look-alike is accepted and matched literally. It repeats the
// agent's rule for restore paths (internal/api), which is not exported.
func windowsReservedName(name string) bool {
	base := name
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	base = asciiUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len(base) < 4 {
		return false
	}
	switch base[:3] {
	case "COM", "LPT":
		switch digit := base[3:]; {
		case len(digit) == 1 && digit[0] >= '0' && digit[0] <= '9':
			return true
		case digit == "¹", digit == "²", digit == "³":
			return true
		}
	}
	return false
}

// asciiUpper upper-cases the ASCII letters of s and leaves every other byte as
// it is (strings.ToUpper would also fold non-ASCII letters, widening the
// reserved list beyond the names Windows documents).
func asciiUpper(s string) string {
	b := []byte(s)
	for i, ch := range b {
		if ch >= 'a' && ch <= 'z' {
			b[i] = ch - 'a' + 'A'
		}
	}
	return string(b)
}

// unsafeNameErr logs the zip-slip refusal (a class, never the name) and returns
// the error the download fails with.
func (w *Worker) unsafeNameErr(t *target) error {
	w.log.Warn("dump refused: an archive entry name could escape its folder; nothing usable was sent",
		attrDevice(t.dev.ID), attrClass("dump_unsafe_name"))
	return adminpath.NewError(adminpath.CodeResticFailed, restic.ClassGuardRefused)
}

// dumpRun runs one dump child under the idle watchdog and turns its end into
// the download's error, or nil when restic exited 0 and consume read its whole
// output. ctx is the download's stream context (cancelled when dst fails); out
// is the destination guard whose failed flag tells a gone browser from a
// failed run.
func (w *Worker) dumpRun(ctx context.Context, t *target, cmd restic.Command, out *cancelWriter, consume func(io.Reader) error) (execResult, error) {
	limit := dumpIdleLimit()
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	res, err := w.exec(runCtx, t, cmd, w.cfg.Timeouts.Dump, func(r io.Reader) error {
		ir := newIdleReader(r, limit, func() { cancel(errDumpIdle) })
		defer ir.stop()
		cerr := consume(ir)
		if errors.Is(cerr, errUnsafeName) {
			cancel(cerr) // nothing more of this archive is wanted: stop restic now
			return cerr
		}
		// Read to the end of restic's stdout, which comes when it exits, still
		// under the watchdog: after a complete tar restic only removes its lock,
		// and a restic that hangs there is stopped like any stall. After a tar
		// that ended early or a write that failed, restic's own exit code, not
		// a half-read pipe, then says what happened.
		_, _ = io.Copy(io.Discard, ir)
		return cerr
	})
	cause := context.Cause(runCtx)
	parentDone := ctx.Err() != nil && !errors.Is(context.Cause(ctx), errDestFailed)
	shutdownCut := parentDone && errors.Is(context.Cause(ctx), errShutdown)
	switch {
	case shutdownCut:
		// Drain stopped this download (errShutdown): unavailable, as an *adminpath.Error of its own
		// rather than whatever the connection does with a bare cancelled context.
		return res, adminpath.NewError(adminpath.CodeUnavailable, "")
	case out.failed:
		if parentDone {
			return res, ctx.Err()
		}
		return res, adminpath.NewError(adminpath.CodeUnavailable, "")
	case parentDone:
		return res, ctx.Err() // the console went away, or the dump timeout passed
	case err != nil:
		return res, err // the child could not run at all
	case errors.Is(cause, errDumpIdle):
		return res, w.dumpIdleStopped(t, res, limit)
	case errors.Is(cause, errUnsafeName):
		return res, w.unsafeNameErr(t)
	}
	rerr := readError(ctx, res)
	if w.shuttingDown() && endedByStderr(rerr) {
		// The worker is stopping: restic ended with the shutdown, not by anything the storage did,
		// whatever its stderr says (lab step 12: "connection reset" in the stderr of a restic that
		// systemd stopped). The console records the code: unavailable.
		return res, adminpath.NewError(adminpath.CodeUnavailable, "")
	}
	return res, rerr
}

// endedByStderr reports that err is an admin-path error whose class came from restic's stderr
// (storage_unreachable or restic_failed), the only answers a shutdown can explain away. A missing
// repository, a wrong password, a lock or a timeout are facts of their own.
func endedByStderr(err error) bool {
	var ae *adminpath.Error
	return errors.As(err, &ae) && (ae.Code == adminpath.CodeStorageUnreachable || ae.Code == adminpath.CodeResticFailed)
}

// dumpIdleStopped handles a dump child the idle watchdog stopped: one log line
// (a class, never a path), then `restic unlock` through the admin path in the
// background, because a killed restic leaves its lock object in the repository
// (P22 spike, item 6) and the download's answer must not wait for the cleanup.
// The unlock removes stale locks only, so it never touches a live run's lock.
// It is recorded as a console run like every unlock (runs.go) with trigger
// schedule, not manual: manual means an operator asked for it, and this is the
// worker's own stale-lock cleanup, the same one the scheduler's unlock step
// does (runs.trigger_kind has no value of its own for it). Drain waits for it
// at shutdown. The error names the storage when restic's stderr did, else a
// timeout.
func (w *Worker) dumpIdleStopped(t *target, res execResult, limit time.Duration) error {
	deviceID := t.dev.ID
	class := res.errorClass()
	w.log.Warn("dump stopped: restic sent no data within the idle limit; removing its stale lock",
		attrDevice(deviceID), attrClass("dump_idle"), attrElapsed(limit))
	started := w.goBackground(func(bg context.Context) {
		// Drain cancels this unlock when its wait runs out: a failure then is the stop's, not the
		// storage's (withStopEnds, PL-L).
		ctx, cancel := context.WithTimeout(withStopEnds(bg), w.cfg.Timeouts.Unlock+closeTimeout)
		defer cancel()
		ur, err := w.unlock(ctx, deviceID, false, triggerSchedule)
		if err != nil || ur.Exit != 0 {
			w.log.Warn("stale lock not removed after a stalled dump; the next scheduled unlock step retries it",
				attrDevice(deviceID), attrClass("dump_idle_unlock"), attrExit(ur.Exit))
		}
	})
	switch {
	case started:
	case w.inDrill():
		// Drill mode closes the background on purpose (enterDrill), and every read ran with --no-lock:
		// there is no stale lock to remove, and no scheduled unlock step in a drill copy to retry it.
		w.log.Warn("no stale lock to remove after a stalled dump: drill mode, every read ran with no lock",
			attrDevice(deviceID), attrClass("dump_idle_unlock"))
	default:
		w.log.Warn("stale lock not removed after a stalled dump: the worker is shutting down; the next scheduled unlock step retries it",
			attrDevice(deviceID), attrClass("dump_idle_unlock"))
	}
	if storageClass(class) {
		return adminpath.NewError(adminpath.CodeStorageUnreachable, class)
	}
	return adminpath.NewError(adminpath.CodeTimeout, "")
}

// idleReader is the idle watchdog on a child's stdout: onIdle runs when a Read
// has waited limit without getting a byte. The timer runs only inside Read, so
// the time the caller spends writing what it read (a slow browser) never
// counts.
type idleReader struct {
	r     io.Reader
	limit time.Duration
	t     *time.Timer
}

func newIdleReader(r io.Reader, limit time.Duration, onIdle func()) *idleReader {
	t := time.AfterFunc(limit, onIdle)
	t.Stop()
	return &idleReader{r: r, limit: limit, t: t}
}

func (i *idleReader) Read(p []byte) (int, error) {
	i.t.Reset(i.limit)
	n, err := i.r.Read(p)
	i.t.Stop()
	return n, err
}

func (i *idleReader) stop() { i.t.Stop() }

// backgroundWork is a worker's work that outlives the request that started it
// (the stale-lock unlock after a stalled dump). Drain waits for it at
// shutdown; once Drain has begun, nothing new starts.
type backgroundWork struct {
	wg     sync.WaitGroup
	ctx    context.Context // cancelled when Drain's wait runs out
	cancel context.CancelFunc
	closed bool // Drain has begun
}

// backgroundOf holds each worker's background work, created on first use.
// It lives beside Worker rather than in it so that this file alone owns the
// mechanism; a Worker is long-lived (one per process), so the map stays small.
var (
	backgroundMu sync.Mutex
	backgroundOf = map[*Worker]*backgroundWork{}
)

// background returns w's background work, creating it. The caller holds
// backgroundMu.
func (w *Worker) background() *backgroundWork {
	b := backgroundOf[w]
	if b == nil {
		ctx, cancel := context.WithCancel(context.Background())
		b = &backgroundWork{ctx: ctx, cancel: cancel}
		backgroundOf[w] = b
	}
	return b
}

// goBackground runs fn in a goroutine that Drain waits for, with a context
// that Drain cancels when its wait runs out. It runs nothing and returns
// false once Drain has begun.
func (w *Worker) goBackground(fn func(ctx context.Context)) bool {
	backgroundMu.Lock()
	defer backgroundMu.Unlock()
	b := w.background()
	if b.closed {
		return false
	}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		fn(b.ctx)
	}()
	return true
}

// Drain implements adminpath.Drainer: adminpath.Serve calls it once the
// admin-path server has shut down. It refuses new background work, stops the
// downloads still streaming (restic is interrupted, or killed where Windows
// cannot interrupt it), waits for the running work until ctx ends, then
// cancels it and waits at most closeTimeout more for it to record its run as
// interrupted, so the process does not close the database under it. Last it
// removes the stale lock a download cut by this shutdown can have left in its
// device repository (unlockCutDumps), bounded by shutdownUnlockBound; any other
// stale lock is removed by the scheduler's unlock step after the next start.
func (w *Worker) Drain(ctx context.Context) {
	backgroundMu.Lock()
	b := w.background()
	b.closed = true
	backgroundMu.Unlock()
	flights := w.stopDumps()
	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		b.cancel()
		t := time.NewTimer(closeTimeout)
		select {
		case <-done:
		case <-t.C:
			w.log.Warn("background work still running at shutdown", attrClass("drain_timeout"))
		}
		t.Stop()
	}
	w.unlockCutDumps(flights)
}

// shutdownStopWait bounds how long Drain waits for a download it stopped to end
// (restic gets runnerWaitDelay to exit after the interrupt, then is killed), and
// shutdownUnlockBound bounds the removal of the stale locks they left, all
// devices together. Both are variables so that a test can shorten them. The
// worker's unit leaves systemd's default 90 s stop timeout, which both fit
// under with the drain grace and the 10 s run close.
var (
	shutdownStopWait    = runnerWaitDelay + 2*time.Second
	shutdownUnlockBound = 20 * time.Second
)

// dumpFlight is one download streaming now.
type dumpFlight struct {
	deviceID string
	stop     context.CancelCauseFunc
	done     chan struct{} // closed when dumpMulti has returned
}

// dumpBegin registers a download of deviceID and returns the context its restic
// runs use, which Drain can cancel (errShutdown).
func (w *Worker) dumpBegin(ctx context.Context, deviceID string) (context.Context, *dumpFlight) {
	ctx, stop := context.WithCancelCause(ctx)
	fl := &dumpFlight{deviceID: deviceID, stop: stop, done: make(chan struct{})}
	w.dumpMu.Lock()
	if w.dumpFlights == nil {
		w.dumpFlights = map[*dumpFlight]struct{}{}
	}
	w.dumpFlights[fl] = struct{}{}
	w.dumpMu.Unlock()
	return ctx, fl
}

// dumpEnd unregisters the download. One that ends in an error while the worker
// is shutting down (Loop's context is done, or Drain has begun) was cut by the
// shutdown, and its device repository may keep the lock of the restic run that
// was killed: the device is remembered for unlockCutDumps. A download that
// completed, or failed before the shutdown began, is not: nothing then waits
// for the lock to go stale, the idle watchdog and the scheduler own that.
func (w *Worker) dumpEnd(fl *dumpFlight, err error) {
	fl.stop(nil)
	w.dumpMu.Lock()
	delete(w.dumpFlights, fl)
	if err != nil && w.shuttingDown() {
		if w.dumpCut == nil {
			w.dumpCut = map[string]struct{}{}
		}
		w.dumpCut[fl.deviceID] = struct{}{}
	}
	w.dumpMu.Unlock()
	close(fl.done)
}

// shuttingDown reports whether the worker is on its way out: Loop's context is
// done, or Drain has begun.
func (w *Worker) shuttingDown() bool {
	if w.stopping.Load() {
		return true
	}
	backgroundMu.Lock()
	defer backgroundMu.Unlock()
	return w.background().closed
}

// stopDumps cancels every download in flight and returns them.
func (w *Worker) stopDumps() []*dumpFlight {
	w.dumpMu.Lock()
	defer w.dumpMu.Unlock()
	out := make([]*dumpFlight, 0, len(w.dumpFlights))
	for fl := range w.dumpFlights {
		fl.stop(errShutdown)
		out = append(out, fl)
	}
	return out
}

// unlockCutDumps is the last step of Drain: it waits (shutdownStopWait) for the
// stopped downloads to end, then runs `restic unlock` (stale locks only, never
// --remove-all) against the repository of every device whose download the
// shutdown cut, all together under shutdownUnlockBound. A killed restic leaves
// its lock object behind (P22 spike, item 6), and nothing else would remove it
// until a scheduler pass defers three times in a row. Each is recorded as a
// console run like any unlock, trigger schedule. Drill mode runs every read
// without a lock, so there is nothing to remove.
func (w *Worker) unlockCutDumps(flights []*dumpFlight) {
	if len(flights) > 0 {
		t := time.NewTimer(shutdownStopWait)
		for _, fl := range flights {
			select {
			case <-fl.done:
			case <-t.C:
				w.log.Warn("download still running at shutdown", attrClass("drain_dump_timeout"))
				t.Reset(0)
			}
		}
		t.Stop()
	}
	w.dumpMu.Lock()
	devices := w.dumpCut
	w.dumpCut = nil
	w.dumpMu.Unlock()
	if devices == nil {
		devices = map[string]struct{}{}
	}
	for _, fl := range flights {
		devices[fl.deviceID] = struct{}{}
	}
	if len(devices) == 0 || w.inDrill() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), shutdownUnlockBound)
	defer cancel()
	var wg sync.WaitGroup
	for id := range devices {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ur, err := w.unlock(ctx, id, false, triggerSchedule)
			if err != nil || ur.Exit != 0 {
				w.log.Warn("stale lock not removed after a download cut by shutdown; the next scheduled unlock step retries it",
					attrDevice(id), attrClass("dump_shutdown_unlock"), attrExit(ur.Exit))
				return
			}
			w.log.Info("download cut by shutdown: its stale lock was removed", attrDevice(id))
		}()
	}
	wg.Wait()
}

// zipBuilder writes the download's zip.
type zipBuilder struct {
	zw      *zip.Writer
	skipped adminpath.DumpSkipped
}

// dir adds a folder entry ("name/").
func (b *zipBuilder) dir(name string, mtime time.Time) error {
	h := &zip.FileHeader{Name: name + "/", Method: zip.Store}
	if !mtime.IsZero() {
		h.Modified = mtime
	}
	_, err := b.zw.CreateHeader(h)
	return err
}

// file adds a file entry and returns the writer for its bytes.
func (b *zipBuilder) file(name string, mtime time.Time) (io.Writer, error) {
	h := &zip.FileHeader{Name: name, Method: zip.Deflate}
	if !mtime.IsZero() {
		h.Modified = mtime
	}
	return b.zw.CreateHeader(h)
}

// addTar re-emits one folder's `dump -a tar` stream into the zip. Every entry
// must lie under the selected folder (restic names it by its full snapshot path
// without the leading "/"); it is renamed to the selection's entry name plus
// its path below the folder, and that name must pass safeEntryName. A failure
// of either is errUnsafeName, which refuses the whole download. Regular files
// and folders are written; everything else is counted. The snapshot root has
// no name, so its entries keep their snapshot paths without the leading "/".
func (b *zipBuilder) addTar(r io.Reader, s *selection) error {
	prefix := strings.TrimPrefix(s.path, "/") // "" for the snapshot root
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		switch {
		case err == io.EOF:
			return nil
		case errors.Is(err, tar.ErrInsecurePath):
			return errUnsafeName
		case err != nil:
			return err
		}
		raw := strings.TrimSuffix(hdr.Name, "/")
		if raw == prefix {
			if hdr.Typeflag == tar.TypeDir {
				continue // the folder's own entry is already written
			}
			return errUnsafeName
		}
		name := raw
		if !s.root {
			rest, ok := strings.CutPrefix(raw, prefix+"/")
			if !ok {
				return errUnsafeName
			}
			name = s.name + "/" + rest
		}
		if !safeEntryName(name) {
			return errUnsafeName
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := b.dir(name, hdr.ModTime); err != nil {
				return err
			}
		case tar.TypeReg:
			fw, err := b.file(name, hdr.ModTime)
			if err != nil {
				return err
			}
			if _, err := io.Copy(fw, tr); err != nil {
				return err
			}
		default:
			b.skipped.Add(tarSkipKind(hdr.Typeflag))
		}
	}
}

// finish writes CRYOBACKUP-SKIPPED.txt when anything was left out, then the
// central directory.
func (b *zipBuilder) finish(now time.Time) error {
	if total := b.skipped.Total(); total > 0 {
		var sb strings.Builder
		fmt.Fprintf(&sb, "CryoBackup left %d item(s) out of this download because they are not regular files or folders.\r\n", total)
		sb.WriteString("Their names are not listed here.\r\n\r\n")
		for _, l := range skippedLines(b.skipped) {
			if l.n > 0 {
				fmt.Fprintf(&sb, "%s: %d\r\n", l.label, l.n)
			}
		}
		fw, err := b.file(skippedEntryName, now)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(fw, sb.String()); err != nil {
			return err
		}
	}
	return b.zw.Close()
}
