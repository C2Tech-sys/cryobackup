package maintain

import (
	"container/list"
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/logx"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// The browse cache (ADR 0036, ticket PL-L). The restore wizard browses a snapshot one folder at a
// time, and every click was one `restic ls`: 2.94 s at p50 on production, about three quarters of
// it the cost of opening the repository (rclone start, key derivation, TLS, key and config round
// trips). A restic snapshot never changes while it exists, so the children of one folder of one
// snapshot of one device repository are the same on every call. The worker keeps them:
//
//   - Key: the device, its repository (restic.AdminRepository, as prepare builds it), the FULL
//     snapshot id (64 hex digits, compared whole, never by prefix) and the folder, cleaned
//     (path.Clean). A request that names "latest" or a short id never reads the cache (latest
//     moves, and a prefix is not an identity); its listing may fill the cache under the full id
//     restic reported for it.
//   - Stored: only a listing that is complete and successful: restic exited 0, its whole JSON
//     stream was read without a decode error, the run was neither cancelled nor timed out, and the
//     snapshot id restic printed is a full id equal to the requested one. An error, a stopped run
//     and a listing over the per-entry budget are never stored.
//   - Bounds: Config.LsCacheEntries listings (default 1024) and Config.LsCacheBytes (default
//     64 MiB, counted as the bytes of every child's name and path plus a fixed overhead per child),
//     least recently used evicted first; one listing may take a quarter of the bytes at most; every
//     entry expires Config.LsCacheTTL after it was stored (default 15 minutes).
//   - Single flight: identical requests in flight at once (same key as given, same window) run
//     restic once and share its answer, error included. The run belongs to no one caller: it goes
//     on while any of them still waits, and is cancelled when the last one goes away.
//   - Invalidation: every forget or prune run of a device (execHeld, whatever its outcome, from the
//     scheduler or the admin path) and every purge request (before and after) drop the device's
//     entries and bump its generation, so a listing that was being read while it happened is not
//     stored when it finishes.
//   - Drill mode neither reads nor fills it (Worker.Ls).
//   - Memory only: nothing is written to disk. Entries hold client paths (PATH-BEARING): they are
//     returned to the console and never logged; a cache hit logs counts only.

// The browse cache defaults (Config.LsCacheEntries, LsCacheBytes, LsCacheTTL).
//
// 1024 folders is far more than a technician opens in one restore session, across several
// sessions at once. 64 MiB bounds the worst case on a console host that already gives restic
// several hundred MiB per process for a prune; at about 300 bytes per child (a 100-byte path,
// its name, the overhead) one listing may hold some 55 000 children before it exceeds its quarter
// and is answered without being kept. 15 minutes covers going back up and down a tree and
// reopening the wizard during one restore, and limits how long a snapshot removed by something
// other than this worker (a forget by hand with the admin credential) can still be browsed.
const (
	DefaultLsCacheEntries       = 1024
	DefaultLsCacheBytes   int64 = 64 << 20
	DefaultLsCacheTTL           = 15 * time.Minute
)

// lsNodeOverhead is what one cached child costs beyond the bytes of its strings (the Node struct,
// its times and numbers, the slice slot), and lsEntryOverhead what one listing costs beyond its
// children (the snapshot document, the key, the list element). Approximations, on purpose: the
// byte bound is a budget, not an accounting of the heap.
const (
	lsNodeOverhead  = 160
	lsEntryOverhead = 512
)

// lsQuery is one browse request after its window and folder are normalised.
type lsQuery struct {
	snap   string // as the request gives it: a full id, a prefix or "latest"
	dir    string // absolute and cleaned; a relative value is left for restic.Ls to refuse
	offset int
	limit  int
}

// newLsQuery applies Ls's defaults: Limit adminpath.DefaultLsLimit when zero, never above
// adminpath.MaxLsLimit; Offset at least 0; Dir "/" when empty, cleaned when absolute.
func newLsQuery(req adminpath.LsRequest) lsQuery {
	limit := req.Limit
	if limit <= 0 {
		limit = adminpath.DefaultLsLimit
	}
	if limit > adminpath.MaxLsLimit {
		limit = adminpath.MaxLsLimit
	}
	dir := req.Dir
	if dir == "" {
		dir = "/"
	}
	if strings.HasPrefix(dir, "/") {
		dir = path.Clean(dir)
	}
	return lsQuery{snap: req.SnapshotID, dir: dir, offset: max(req.Offset, 0), limit: limit}
}

// fullSnapshotID reports whether s is a whole restic snapshot id: 64 lower-case hex digits.
func fullSnapshotID(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// lsNodeSize is what one child counts against the byte budget.
func lsNodeSize(n restic.Node) int64 {
	return int64(len(n.Name)+len(n.Path)+len(n.Type)+len(n.Permissions)) + lsNodeOverhead
}

// lsKey identifies one listing.
type lsKey struct {
	device string
	repo   string
	snap   string // a full snapshot id once stored; as requested in a flight key
	dir    string
}

// lsEntry is one stored listing.
//
// PATH-BEARING: snap.Paths and every node are client paths; never log them.
type lsEntry struct {
	key     lsKey
	snap    restic.LsSnapshot
	nodes   []restic.Node // every child of key.dir, in restic's order
	size    int64
	expires time.Time
}

// window is the Offset..Offset+Limit view of the listing, as Ls answers it from a restic run.
func (e *lsEntry) window(offset, limit int) adminpath.LsResult {
	n := len(e.nodes)
	start := min(offset, n)
	end := min(start+limit, n)
	out := adminpath.LsResult{Snapshot: e.snap, Total: n}
	out.Nodes = append([]restic.Node{}, e.nodes[start:end]...)
	out.Truncated = n-len(out.Nodes) > offset
	return out
}

// lsFlightKey identifies identical requests: the key as requested, and the window.
type lsFlightKey struct {
	key           lsKey
	offset, limit int
}

// lsFlight is one restic run that identical requests share. res and err are written once, before
// done is closed, and read only after it is.
type lsFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int // guarded by lsCache.mu
	res     adminpath.LsResult
	err     error
}

// lsCache is the browse cache. The zero value is not usable; newLsCache builds one. A nil
// *lsCache is "no cache" for the Worker.
type lsCache struct {
	maxEntries int
	maxBytes   int64
	ttl        time.Duration

	mu      sync.Mutex
	lru     *list.List // of *lsEntry, the most recently used at the front
	entries map[lsKey]*list.Element
	bytes   int64
	gen     map[string]uint64 // per device: bumped by invalidate
	flights map[lsFlightKey]*lsFlight
}

// newLsCache builds the cache with its bounds; nil (no cache) when any bound is not positive.
func newLsCache(entries int, bytes int64, ttl time.Duration) *lsCache {
	if entries <= 0 || bytes <= 0 || ttl <= 0 {
		return nil
	}
	return &lsCache{
		maxEntries: entries,
		maxBytes:   bytes,
		ttl:        ttl,
		lru:        list.New(),
		entries:    map[lsKey]*list.Element{},
		gen:        map[string]uint64{},
		flights:    map[lsFlightKey]*lsFlight{},
	}
}

// entryBudget is the most one listing may count: a quarter of the byte bound, so that one huge
// folder cannot push every other listing out.
func (c *lsCache) entryBudget() int64 { return max(c.maxBytes/4, 1) }

// window answers from a stored, unexpired listing and marks it used.
func (c *lsCache) window(k lsKey, offset, limit int, now time.Time) (adminpath.LsResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[k]
	if !ok {
		return adminpath.LsResult{}, false
	}
	e := el.Value.(*lsEntry)
	if !now.Before(e.expires) {
		c.removeLocked(el)
		return adminpath.LsResult{}, false
	}
	c.lru.MoveToFront(el)
	return e.window(offset, limit), true
}

// put stores e unless the device was invalidated since gen was read, or e is over the per-entry
// budget. It drops expired entries, then the least recently used until both bounds hold.
func (c *lsCache) put(e *lsEntry, gen uint64, now time.Time) bool {
	if e.size > c.entryBudget() {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen[e.key.device] != gen {
		return false
	}
	if el, ok := c.entries[e.key]; ok {
		c.removeLocked(el)
	}
	e.expires = now.Add(c.ttl)
	c.entries[e.key] = c.lru.PushFront(e)
	c.bytes += e.size
	for el := c.lru.Back(); el != nil; {
		prev := el.Prev()
		if !now.Before(el.Value.(*lsEntry).expires) {
			c.removeLocked(el)
		}
		el = prev
	}
	for c.lru.Len() > 0 && (c.lru.Len() > c.maxEntries || c.bytes > c.maxBytes) {
		c.removeLocked(c.lru.Back())
	}
	return true
}

// removeLocked drops one entry. The caller holds c.mu.
func (c *lsCache) removeLocked(el *list.Element) {
	e := c.lru.Remove(el).(*lsEntry)
	delete(c.entries, e.key)
	c.bytes -= e.size
}

// invalidate drops every entry of device, bumps its generation (a listing being read now is not
// stored when it finishes) and detaches its flights (a request that comes after this starts a new
// run instead of joining one that began before it). It returns how many entries it dropped.
func (c *lsCache) invalidate(device string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen[device]++
	n := 0
	for el := c.lru.Front(); el != nil; {
		next := el.Next()
		if el.Value.(*lsEntry).key.device == device {
			c.removeLocked(el)
			n++
		}
		el = next
	}
	for k := range c.flights {
		if k.key.device == device {
			delete(c.flights, k)
		}
	}
	return n
}

// join returns the flight of k, creating it when there is none: leader is then true, and gen is
// the device's generation the leader must store under. cancel stops the run of a new flight.
func (c *lsCache) join(k lsFlightKey, cancel context.CancelFunc) (fl *lsFlight, gen uint64, leader bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if fl, ok := c.flights[k]; ok {
		fl.waiters++
		return fl, 0, false
	}
	fl = &lsFlight{done: make(chan struct{}), cancel: cancel, waiters: 1}
	c.flights[k] = fl
	return fl, c.gen[k.key.device], true
}

// leave is a waiter that went away before the flight ended. The last one cancels the run and
// detaches the flight, so a later identical request starts a run of its own.
func (c *lsCache) leave(k lsFlightKey, fl *lsFlight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fl.waiters--
	if fl.waiters <= 0 {
		if c.flights[k] == fl {
			delete(c.flights, k)
		}
		fl.cancel()
	}
}

// finish ends a flight whose res and err are set.
func (c *lsCache) finish(k lsFlightKey, fl *lsFlight) {
	c.mu.Lock()
	if c.flights[k] == fl {
		delete(c.flights, k)
	}
	c.mu.Unlock()
	fl.cancel()
	close(fl.done)
}

// len is the number of stored listings (tests).
func (c *lsCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lru.Len()
}

// lsInvalidate drops the browse cache of a device (a forget, a prune, a purge). Counts only in the
// log.
func (w *Worker) lsInvalidate(deviceID string) {
	c := w.lsCache
	if c == nil {
		return
	}
	if n := c.invalidate(deviceID); n > 0 {
		w.log.Debug("ls cache entries dropped for a device", attrDevice(deviceID), attrCount(n))
	}
}

// lsCached is Ls for a production worker with a cache: from the cache when it holds the folder of
// a snapshot named by its full id, else through one shared flight. It owns t and drops it.
func (w *Worker) lsCached(ctx context.Context, c *lsCache, t *target, q lsQuery) (adminpath.LsResult, error) {
	start := w.clock()
	key := lsKey{device: t.dev.ID, repo: t.env.Repository, snap: q.snap, dir: q.dir}
	if fullSnapshotID(q.snap) {
		if out, ok := c.window(key, q.offset, q.limit, start); ok {
			t.drop()
			out.ResultMeta = okMeta(w.clock().Sub(start))
			w.log.Info("ls served from cache", attrDevice(key.device), attrCount(len(out.Nodes)), logx.Count("total", out.Total))
			return out, nil
		}
	}
	fk := lsFlightKey{key: key, offset: q.offset, limit: q.limit}
	// The run outlives the caller that started it when others wait for it too: its context keeps
	// the caller's values, not its cancellation (leave cancels it when the last waiter goes).
	fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	fl, gen, leader := c.join(fk, cancel)
	if leader {
		go w.lsFly(fctx, c, fk, fl, t, q, gen)
	} else {
		cancel()
		t.drop()
	}
	select {
	case <-fl.done:
		if fl.err != nil {
			return adminpath.LsResult{}, fl.err
		}
		out := fl.res
		out.Nodes = append([]restic.Node{}, fl.res.Nodes...)
		return out, nil
	case <-ctx.Done():
		c.leave(fk, fl)
		return adminpath.LsResult{}, ctx.Err()
	}
}

// lsFly runs the flight's restic and stores a listing the cache may keep.
func (w *Worker) lsFly(ctx context.Context, c *lsCache, fk lsFlightKey, fl *lsFlight, t *target, q lsQuery, gen uint64) {
	defer t.drop()
	out, entry, err := w.lsList(ctx, t, q, c.entryBudget())
	if err == nil && entry != nil && ctx.Err() == nil {
		entry.key = lsKey{device: fk.key.device, repo: fk.key.repo, snap: entry.snap.ID, dir: q.dir}
		c.put(entry, gen, w.clock())
	}
	fl.res, fl.err = out, err
	c.finish(fk, fl)
}

// lsList runs `restic ls --json --no-lock <snap> <dir>` for t and keeps the window of q. With
// budget > 0 it also collects every child while their size stays within budget, and returns them
// as an entry the cache may store when the listing is complete and successful and names a full
// snapshot id equal to a full id requested; otherwise the entry is nil. A failure the worker's own
// stop explains (a class from restic's stderr while it is stopping) is code unavailable, as for a
// download (PL-L, dumpRun).
func (w *Worker) lsList(ctx context.Context, t *target, q lsQuery, budget int64) (adminpath.LsResult, *lsEntry, error) {
	cmd, err := restic.Ls(q.snap, q.dir, w.noLockCommon())
	if err != nil {
		return adminpath.LsResult{}, nil, adminpath.NewError(adminpath.CodeInvalidRequest, "")
	}
	self := strings.TrimRight(q.dir, "/") // "" for the roots: no node to drop
	out := adminpath.LsResult{Nodes: []restic.Node{}}
	total := 0
	collect := budget > 0
	var all []restic.Node
	var size int64 = lsEntryOverhead + int64(len(q.dir))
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
				out.Snapshot = m
			case restic.Node:
				if self != "" && m.Path == self {
					continue
				}
				if total >= q.offset && len(out.Nodes) < q.limit {
					out.Nodes = append(out.Nodes, m)
				}
				total++
				if collect {
					size += lsNodeSize(m)
					if size > budget {
						collect, all = false, nil // too big to keep: answered, not stored
					} else {
						all = append(all, m)
					}
				}
			}
		}
	})
	if err != nil {
		return adminpath.LsResult{}, nil, err
	}
	if rerr := readError(ctx, res); rerr != nil {
		if w.shuttingDown() && endedByStderr(rerr) {
			return adminpath.LsResult{}, nil, adminpath.NewError(adminpath.CodeUnavailable, "")
		}
		return adminpath.LsResult{}, nil, rerr
	}
	out.Total = total
	out.Truncated = total-len(out.Nodes) > q.offset // children after the window; no overflow for a huge Offset
	out.ResultMeta = okMeta(res.Elapsed)

	id := out.Snapshot.ID
	complete := res.Exit == 0 && !res.Canceled && !res.TimedOut && res.StdoutErr == nil
	if !collect || !complete || !fullSnapshotID(id) || (fullSnapshotID(q.snap) && q.snap != id) {
		return out, nil, nil
	}
	if all == nil {
		all = []restic.Node{}
	}
	return out, &lsEntry{snap: out.Snapshot, nodes: all, size: size}, nil
}
