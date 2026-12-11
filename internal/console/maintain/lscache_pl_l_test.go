package maintain

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// PL-L items 1 and 2 (ADR 0036): the browse cache of Worker.Ls and the unlocked browse ls.
// Without lscache_pl_l.go every test below that counts restic runs fails: each Ls ran restic.

// plTree is `ls --json` of multiTree with three children; its snapshot is dumpSnapID, a full id.
var plTree = lsTreeJSON(lsNode("alpha", "dir"), lsNode("beta.txt", "file"), lsNode("gamma.txt", "file"))

func plLsReq(e *tenv, snap, dir string, off, lim int) adminpath.LsRequest {
	return adminpath.LsRequest{DeviceRequest: dev(e.esc), SnapshotID: snap, Dir: dir, Offset: off, Limit: lim}
}

// plLsCalls counts the restic ls runs so far.
func plLsCalls(e *tenv) int {
	n := 0
	for _, c := range e.repoCalls() {
		if c.Args[0] == "ls" {
			n++
		}
	}
	return n
}

func plNames(r adminpath.LsResult) string {
	var names []string
	for _, n := range r.Nodes {
		names = append(names, n.Name)
	}
	return strings.Join(names, ",")
}

func plMustLs(t *testing.T, e *tenv, req adminpath.LsRequest) adminpath.LsResult {
	t.Helper()
	r, err := e.w.Ls(e.ctx, req)
	if err != nil {
		t.Fatalf("ls: %v", err)
	}
	return r
}

func plWantCalls(t *testing.T, e *tenv, want int, why string) {
	t.Helper()
	if got := plLsCalls(e); got != want {
		t.Fatalf("%d restic ls runs, want %d: %s", got, want, why)
	}
}

// TestPLLCacheServesARepeatedFolderWithoutRestic: the second listing of a folder of a snapshot
// named by its full id (another window, the folder spelled with a trailing slash) comes from the
// cache, with the window, Total and Truncated a restic run would give; the log says so with counts
// and holds no name or path.
func TestPLLCacheServesARepeatedFolderWithoutRestic(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Stdout: "inline:" + plTree}}, nil)
	r1 := plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	if plNames(r1) != "alpha,beta.txt,gamma.txt" || r1.Total != 3 || r1.Truncated {
		t.Fatalf("first listing = %q total %d truncated %v", plNames(r1), r1.Total, r1.Truncated)
	}
	r2 := plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree+"/", 1, 1))
	if plNames(r2) != "beta.txt" || r2.Total != 3 || !r2.Truncated || r2.Snapshot.ID != dumpSnapID || r2.Outcome != restic.OutcomeSuccess {
		t.Fatalf("cached window = %q total %d truncated %v snapshot %q outcome %q", plNames(r2), r2.Total, r2.Truncated, r2.Snapshot.ID, r2.Outcome)
	}
	r3 := plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 5, 10)) // past the end: empty, not truncated
	if len(r3.Nodes) != 0 || r3.Total != 3 || r3.Truncated {
		t.Fatalf("window past the end = %q total %d truncated %v", plNames(r3), r3.Total, r3.Truncated)
	}
	plWantCalls(t, e, 1, "the same folder of the same snapshot was listed again")
	logs := e.logs.String()
	if !strings.Contains(logs, "ls served from cache") {
		t.Fatalf("no cache hit in the log:\n%s", logs)
	}
	for _, leak := range []string{"alpha", "beta.txt", "gamma.txt", "/C/fixture"} {
		if strings.Contains(logs, leak) {
			t.Fatalf("the log holds %q:\n%s", leak, logs)
		}
	}
}

// TestPLLCacheComparesFullSnapshotIDsOnly: "latest" and a short id never read the cache; a listing
// asked for as "latest" fills it under the full id restic reported; another full id that shares the
// first 8 digits is another snapshot. A listing whose snapshot line names another full id than the
// one asked for is not stored (TestPLLCacheStoresNoListingOfAnotherSnapshotThanAsked).
func TestPLLCacheComparesFullSnapshotIDsOnly(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Stdout: "inline:" + plTree}}, nil)
	plMustLs(t, e, plLsReq(e, "latest", multiTree, 0, 0))
	plMustLs(t, e, plLsReq(e, "latest", multiTree, 0, 0))
	plWantCalls(t, e, 2, "latest moves: it is never answered from the cache")
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	plWantCalls(t, e, 2, "the latest listing named the full id; that id is answered from the cache")
	plMustLs(t, e, plLsReq(e, dumpSnapID[:8], multiTree, 0, 0))
	plWantCalls(t, e, 3, "a short id is not compared by prefix")
	other := dumpSnapID[:8] + strings.Repeat("0", 56)
	plMustLs(t, e, plLsReq(e, other, multiTree, 0, 0))
	plMustLs(t, e, plLsReq(e, other, multiTree, 0, 0))
	plWantCalls(t, e, 5, "another full id is never answered from the listing of the first")
	if !fullSnapshotID(dumpSnapID) || fullSnapshotID(dumpSnapID[:63]) || fullSnapshotID(strings.ToUpper(dumpSnapID)) || fullSnapshotID("latest") {
		t.Fatal("fullSnapshotID accepts only 64 lower-case hex digits")
	}
}

// TestPLLCacheStoresNoListingOfAnotherSnapshotThanAsked: restic is asked for the full id `other` and
// its snapshot line names dumpSnapID (a fake that answers every ls with dumpSnapID's listing). The
// run is answered, but nothing is stored: the full id asked for is not the one restic reported, so a
// later request for dumpSnapID itself runs restic instead of being served from that listing.
// Killed mutant: the `q.snap != id` comparison in lsList deleted.
func TestPLLCacheStoresNoListingOfAnotherSnapshotThanAsked(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Stdout: "inline:" + plTree}}, nil)
	other := dumpSnapID[:8] + strings.Repeat("0", 56)
	plMustLs(t, e, plLsReq(e, other, multiTree, 0, 0))
	plWantCalls(t, e, 1, "the asked listing runs restic")
	if n := e.w.lsCache.len(); n != 0 {
		t.Fatalf("%d listings stored for a snapshot id other than the one asked for", n)
	}
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	plWantCalls(t, e, 2, "dumpSnapID was never listed under its own request: it runs restic")
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	plWantCalls(t, e, 2, "its own listing is stored")
}

// TestPLLCacheEntriesExpire: an entry lives DefaultLsCacheTTL after it was stored.
func TestPLLCacheEntriesExpire(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Stdout: "inline:" + plTree}}, nil)
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	e.clk.Advance(DefaultLsCacheTTL - time.Second)
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	plWantCalls(t, e, 1, "within the TTL")
	e.clk.Advance(2 * time.Second)
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	plWantCalls(t, e, 2, "past the TTL the folder is listed again")
}

// TestPLLCacheNeverStoresAFailure: a failed ls (here the error of a pack a prune removed under an
// unlocked ls) is the ordinary ls error, nothing is stored, the storage is not marked down, and the
// operator's next click runs restic again; only its success is stored.
func TestPLLCacheNeverStoresAFailure(t *testing.T) {
	const packGone = "inline:Fatal: failed to load tree 6ca08b58: ReadFull(<data/0a1b2c3d4e>): <data/0a1b2c3d4e> does not exist\n"
	e := newTenv(t, []fakeRule{{Cmd: "ls", Exit: 1, Stderr: packGone}}, nil)
	ok := true
	e.w.storageOK.Store(&ok)
	_, err := e.w.Ls(e.ctx, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	var ae *adminpath.Error
	if !errors.As(err, &ae) || ae.Code != adminpath.CodeResticFailed {
		t.Fatalf("error = %v, want code restic_failed", err)
	}
	if p := e.w.storageOK.Load(); p == nil || !*p {
		t.Fatal("a pack removed under the listing turned the storage result to unreachable")
	}
	if n := e.w.lsCache.len(); n != 0 {
		t.Fatalf("%d listings stored after a failed run", n)
	}
	e.scenario([]fakeRule{{Cmd: "ls", Stdout: "inline:" + plTree}})
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	plWantCalls(t, e, 2, "the retry after the failure runs restic")
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	plWantCalls(t, e, 2, "the successful retry is stored")
}

// TestPLLCacheRunsOneResticForIdenticalRequests: identical requests in flight at once run restic
// once and share its answer, and its error.
func TestPLLCacheRunsOneResticForIdenticalRequests(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Stdout: "inline:" + plTree, SleepMS: 1500}}, nil)
	const n = 6
	run := func(dir string) ([]adminpath.LsResult, []error) {
		res := make([]adminpath.LsResult, n)
		errs := make([]error, n)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				res[i], errs[i] = e.w.Ls(e.ctx, plLsReq(e, dumpSnapID, dir, 0, 0))
			}()
		}
		close(start)
		wg.Wait()
		return res, errs
	}
	res, errs := run(multiTree)
	for i := range n {
		if errs[i] != nil || plNames(res[i]) != "alpha,beta.txt,gamma.txt" {
			t.Fatalf("request %d: %q, %v", i, plNames(res[i]), errs[i])
		}
	}
	plWantCalls(t, e, 1, "six identical requests in flight share one run")

	e.scenario([]fakeRule{{Cmd: "ls", Exit: 1, SleepMS: 1500, Stderr: "inline:Fatal: no matching ID found for prefix\n"}})
	_, errs = run(multiTree + "/alpha")
	for i := range n {
		wantCode(t, errs[i], adminpath.CodeResticFailed, "")
	}
	plWantCalls(t, e, 2, "six identical failing requests share one run and its error")
}

// TestPLLCacheDoesNotStoreACancelledRun: the only caller goes away; its run is cancelled, nothing is
// stored, and the next identical request starts a run of its own instead of joining the dead one.
func TestPLLCacheDoesNotStoreACancelledRun(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Stdout: "inline:" + plTree, SleepMS: 4000}}, nil)
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, err := e.w.Ls(ctx, plLsReq(e, dumpSnapID, multiTree, 0, 0))
		errc <- err
	}()
	deadline := time.Now().Add(30 * time.Second)
	for plLsCalls(e) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the ls never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Ls did not return when its caller went away")
	}
	e.scenario([]fakeRule{{Cmd: "ls", Stdout: "inline:" + plTree}})
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	plWantCalls(t, e, 2, "the request after the cancelled one runs restic")
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	plWantCalls(t, e, 2, "its successful run is stored")
}

// plWaiters is the number of callers on all flights now, 0 when there is none.
func plWaiters(e *tenv) int {
	c := e.w.lsCache
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, fl := range c.flights {
		n += fl.waiters
	}
	return n
}

// TestPLLCacheLeaderGoingAwayDoesNotCancelTheOthersRun: the caller that started the run goes away
// while a second one waits for the same run. The run keeps going, the waiter gets the whole
// listing, and it is stored (the next request is answered from the cache). Only the last waiter to
// leave cancels the run (TestPLLCacheDoesNotStoreACancelledRun).
// Killed mutant: leave cancels the run whenever any waiter goes (`if fl.waiters <= 0` -> `if true`).
func TestPLLCacheLeaderGoingAwayDoesNotCancelTheOthersRun(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Stdout: "inline:" + plTree, SleepMS: 4000}}, nil)
	leaderCtx, cancelLeader := context.WithCancel(e.ctx)
	defer cancelLeader()
	leaderErr := make(chan error, 1)
	go func() {
		_, err := e.w.Ls(leaderCtx, plLsReq(e, dumpSnapID, multiTree, 0, 0))
		leaderErr <- err
	}()
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor("the leader's restic ls", func() bool { return plLsCalls(e) == 1 })
	type answer struct {
		res adminpath.LsResult
		err error
	}
	waiter := make(chan answer, 1)
	go func() {
		r, err := e.w.Ls(e.ctx, plLsReq(e, dumpSnapID, multiTree, 0, 0))
		waiter <- answer{r, err}
	}()
	waitFor("the second caller to join the flight", func() bool { return plWaiters(e) == 2 })
	cancelLeader()
	select {
	case err := <-leaderErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("leader error = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the leader's Ls did not return when its caller went away")
	}
	select {
	case a := <-waiter:
		if a.err != nil || plNames(a.res) != "alpha,beta.txt,gamma.txt" {
			t.Fatalf("waiter: %q, %v; want the whole listing", plNames(a.res), a.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the waiter never got its answer")
	}
	plWantCalls(t, e, 1, "the waiter shared the one run")
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	plWantCalls(t, e, 1, "the run the waiter outlived stored its listing")
}

// TestPLLCacheEvictsTheLeastRecentlyUsed: with room for two listings, a third pushes out the one
// used least recently.
func TestPLLCacheEvictsTheLeastRecentlyUsed(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Stdout: "inline:" + plTree}}, func(c *Config) { c.LsCacheEntries = 2 })
	a, b, c := multiTree+"/a", multiTree+"/b", multiTree+"/c"
	plMustLs(t, e, plLsReq(e, dumpSnapID, a, 0, 0))
	plMustLs(t, e, plLsReq(e, dumpSnapID, b, 0, 0))
	plMustLs(t, e, plLsReq(e, dumpSnapID, a, 0, 0)) // a is now the most recently used
	plWantCalls(t, e, 2, "a was stored")
	plMustLs(t, e, plLsReq(e, dumpSnapID, c, 0, 0)) // pushes out b
	plMustLs(t, e, plLsReq(e, dumpSnapID, a, 0, 0))
	plWantCalls(t, e, 3, "a stays")
	plMustLs(t, e, plLsReq(e, dumpSnapID, b, 0, 0))
	plWantCalls(t, e, 4, "b was evicted")
	if n := e.w.lsCache.len(); n != 2 {
		t.Fatalf("%d listings stored, want at most 2", n)
	}
}

// TestPLLCacheSkipsAListingOverItsBudget: a listing larger than a quarter of the byte bound is
// answered in full and not stored.
func TestPLLCacheSkipsAListingOverItsBudget(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Stdout: "inline:" + plTree}}, func(c *Config) { c.LsCacheBytes = 4 * 600 })
	for range 2 {
		if r := plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0)); plNames(r) != "alpha,beta.txt,gamma.txt" {
			t.Fatalf("listing = %q", plNames(r))
		}
	}
	plWantCalls(t, e, 2, "a listing over the per-entry budget is not stored")
	if n := e.w.lsCache.len(); n != 0 {
		t.Fatalf("%d listings stored", n)
	}
}

// TestPLLCacheEvictsByTotalBytes: the byte bound holds; one entry over the per-entry budget is
// refused.
func TestPLLCacheEvictsByTotalBytes(t *testing.T) {
	c := newLsCache(100, 1200, time.Hour) // per-entry budget 300
	now := time.Unix(1_800_000_000, 0)
	key := func(dir string) lsKey { return lsKey{device: "dev", snap: dumpSnapID, dir: dir} }
	for _, d := range []string{"/a", "/b", "/c", "/d", "/e"} {
		if !c.put(&lsEntry{key: key(d), size: 300}, 0, now) {
			t.Fatalf("put %s refused", d)
		}
	}
	if c.len() != 4 || c.bytes != 1200 {
		t.Fatalf("%d entries, %d bytes; want 4 and 1200", c.len(), c.bytes)
	}
	if _, ok := c.window(key("/a"), 0, 10, now); ok {
		t.Fatal("the least recently used entry was not evicted")
	}
	if _, ok := c.window(key("/e"), 0, 10, now); !ok {
		t.Fatal("the newest entry is missing")
	}
	if c.put(&lsEntry{key: key("/big"), size: 301}, 0, now) {
		t.Fatal("an entry over the per-entry budget was stored")
	}
	if newLsCache(-1, 1, time.Second) != nil || newLsCache(1, -1, time.Second) != nil || newLsCache(1, 1, -time.Second) != nil {
		t.Fatal("a negative bound must turn the cache off")
	}
}

// TestPLLInvalidateIsPerDeviceAndBeatsAFillInFlight: invalidating one device leaves the others; a
// listing read while the invalidation happened is not stored; a request after it does not join the
// flight that began before it.
func TestPLLInvalidateIsPerDeviceAndBeatsAFillInFlight(t *testing.T) {
	c := newLsCache(10, 1<<20, time.Hour)
	now := time.Unix(1_800_000_000, 0)
	ka := lsKey{device: "A", snap: dumpSnapID, dir: "/x"}
	kb := lsKey{device: "B", snap: dumpSnapID, dir: "/x"}
	c.put(&lsEntry{key: ka, size: 1}, 0, now)
	c.put(&lsEntry{key: kb, size: 1}, 0, now)
	if n := c.invalidate("A"); n != 1 {
		t.Fatalf("invalidate dropped %d entries, want 1", n)
	}
	if _, ok := c.window(ka, 0, 1, now); ok {
		t.Fatal("device A's listing survived its invalidation")
	}
	if _, ok := c.window(kb, 0, 1, now); !ok {
		t.Fatal("device B's listing went with device A's")
	}
	fk := lsFlightKey{key: lsKey{device: "B", repo: "r", snap: dumpSnapID, dir: "/y"}}
	_, gen, leader := c.join(fk, func() {})
	if !leader {
		t.Fatal("the first request is not the leader")
	}
	c.invalidate("B")
	if c.put(&lsEntry{key: lsKey{device: "B", snap: dumpSnapID, dir: "/y"}, size: 1}, gen, now) {
		t.Fatal("a listing read across an invalidation was stored")
	}
	if _, _, leader := c.join(fk, func() {}); !leader {
		t.Fatal("a request after the invalidation joined the flight that began before it")
	}
}

// TestPLLForgetPruneAndPurgeDropTheDevicesListings: a forget run, a prune run (execHeld, every path
// that runs them) and a purge request each drop the device's listings.
func TestPLLForgetPruneAndPurgeDropTheDevicesListings(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Stdout: "inline:" + plTree}, {Cmd: "forget", Stdout: "inline:[]"}, {Cmd: "prune"}}, nil)
	fill := func() {
		t.Helper()
		plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
		if n := e.w.lsCache.len(); n != 1 {
			t.Fatalf("%d listings stored, want 1", n)
		}
	}
	tg, err := e.w.prepare(e.ctx, e.esc)
	if err != nil {
		t.Fatal(err)
	}
	defer tg.drop()

	fill()
	fcmd, err := restic.Forget(forgetOptions(e.w.common(), adminpath.ForgetRequest{DeviceRequest: dev(e.esc), KeepWithin: "30d", Rules: adminpath.KeepRules{KeepLast: 3}}, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.w.exec(e.ctx, tg, fcmd, time.Minute, nil); err != nil {
		t.Fatal(err)
	}
	if n := e.w.lsCache.len(); n != 0 {
		t.Fatal("a forget run left the device's listings in the cache")
	}

	fill()
	pcmd, err := restic.Prune(restic.PruneOptions{Common: e.w.common(), MaxUnused: "5%"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.w.exec(e.ctx, tg, pcmd, time.Minute, nil); err != nil {
		t.Fatal(err)
	}
	if n := e.w.lsCache.len(); n != 0 {
		t.Fatal("a prune run left the device's listings in the cache")
	}

	fill()
	_, _ = e.w.PurgeRepo(e.ctx, purgeReq(e.esc)) // refused (the device is not retired): the request alone drops them
	if n := e.w.lsCache.len(); n != 0 {
		t.Fatal("a purge request left the device's listings in the cache")
	}
	plWantCalls(t, e, 3, "each fill after an invalidation ran restic")
}

// TestPLLDrillNeitherReadsNorFillsTheCache: a worker in drill mode runs restic for every listing,
// even one the production cache holds, and stores nothing.
func TestPLLDrillNeitherReadsNorFillsTheCache(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Stdout: "inline:" + plTree}}, nil)
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	e.w.enterDrill()
	leaveDrill(t, e.w)
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree, 0, 0))
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree+"/alpha", 0, 0))
	plMustLs(t, e, plLsReq(e, dumpSnapID, multiTree+"/alpha", 0, 0))
	plWantCalls(t, e, 4, "a drill worker reads no cached listing and stores none")
	if n := e.w.lsCache.len(); n != 1 {
		t.Fatalf("%d listings stored, want the 1 from before drill mode", n)
	}
	for _, c := range e.repoCalls()[1:] {
		if !hasArg(c, "--no-lock") || hasArg(c, "--retry-lock") {
			t.Fatalf("drill ls argv %v, want --no-lock and no --retry-lock", c.Args)
		}
	}
}

// TestPLLBrowseLsRunsWithNoLockAndTheDownloadKeepsItsLock: the browse ls carries --no-lock and no
// --retry-lock in production; the download's own ls of its selection and its dump keep the
// repository's lock protocol (--retry-lock, no --no-lock). Without the change the browse ls had
// --retry-lock and no --no-lock.
func TestPLLBrowseLsRunsWithNoLockAndTheDownloadKeepsItsLock(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "ls", Stdout: "inline:" + lsFileJSON}, {Cmd: "dump", Stdout: "inline:" + docxBody}}, nil)
	if _, err := e.w.Ls(e.ctx, adminpath.LsRequest{DeviceRequest: dev(e.esc), SnapshotID: "latest", Dir: dumpTree}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.w.Dump(e.ctx, adminpath.DumpRequest{DeviceRequest: dev(e.esc), SnapshotID: "latest", Path: dumpTree + "/report.docx"}, discard{}); err != nil {
		t.Fatal(err)
	}
	calls := e.repoCalls()
	if len(calls) != 3 || calls[0].Args[0] != "ls" || calls[1].Args[0] != "ls" || calls[2].Args[0] != "dump" {
		t.Fatalf("calls = %v, want browse ls, lookup ls, dump", calls)
	}
	if !hasArg(calls[0], "--no-lock") || hasArg(calls[0], "--retry-lock") {
		t.Fatalf("browse ls argv %v, want --no-lock and no --retry-lock", calls[0].Args)
	}
	for _, c := range calls[1:] {
		if hasArg(c, "--no-lock") || !hasArg(c, "--retry-lock") {
			t.Fatalf("download %s argv %v, want --retry-lock and no --no-lock", c.Args[0], c.Args)
		}
	}
}

// discard is an io.Writer that keeps nothing.
type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
