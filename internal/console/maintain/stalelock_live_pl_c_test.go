package maintain

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// PL-C item 1 with the real restic 0.19.1 and rclone 1.75.1 (skipped unless CRYO_RESTIC and CRYO_RCLONE
// name them, see live_test.go):
//
//	CRYO_RESTIC=<restic> CRYO_RCLONE=<rclone> go test -count=1 -run LivePLC -v ./internal/console/maintain

// plcLiveRepo is a device repository behind the worker's rclone admin path with one 8 MB snapshot.
type plcLiveRepo struct {
	e      *tenv
	remote string
	id     string
	snap   string
	file   string // the snapshot path of the big file
	env    []string
	admin  []string
	bin    string
	r      func(args ...string) (string, string, int)
}

func newPLCLiveRepo(t *testing.T) *plcLiveRepo {
	t.Helper()
	resticBin, rcloneBin := liveBinaries(t)
	remote := t.TempDir()
	conf := filepath.Join(t.TempDir(), "rclone.conf")
	if err := os.WriteFile(conf, []byte("[admin]\ntype = alias\nremote = "+filepath.ToSlash(remote)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, sum, err := hashFile(resticBin)
	if err != nil {
		t.Fatal(err)
	}
	e := newTenv(t, nil, func(c *Config) {
		c.ResticProgram, c.ResticSHA256 = resticBin, sum
		c.RcloneProgram, c.RcloneConfig = rcloneBin, conf
	})
	e.w.clock = time.Now
	e.onlyDevice(e.esc)
	id := e.esc
	if res, err := e.w.Init(e.ctx, adminpath.InitRequest{DeviceRequest: dev(id)}); err != nil || !res.Created {
		t.Fatalf("Init = %+v, %v", res, err)
	}
	repo, err := restic.AdminRepository("admin", e.cfg.Bucket, e.cfg.Prefix, id)
	if err != nil {
		t.Fatal(err)
	}
	env, err := restic.Env{Repository: repo, Password: testPassword, CacheDir: filepath.Join(t.TempDir(), "agent-cache")}.Environ(nil)
	if err != nil {
		t.Fatal(err)
	}
	env = append(env, "RCLONE_CONFIG="+conf)
	admin := restic.AdminOptions(filepath.ToSlash(rcloneBin), false)
	lr := &plcLiveRepo{e: e, remote: remote, id: id, env: env, admin: admin, bin: resticBin}
	lr.r = func(args ...string) (string, string, int) {
		full := append(append([]string{args[0]}, admin...), args[1:]...)
		return agentRestic(t, resticBin, env, full...)
	}
	tree := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	blob := make([]byte, 8<<20)
	_, _ = rand.Read(blob)
	if err := os.WriteFile(filepath.Join(tree, "big.bin"), blob, 0o644); err != nil {
		t.Fatal(err)
	}
	bcmd, err := restic.Backup(restic.BackupOptions{Common: restic.Common{}, Host: id, Roots: []string{tree}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // two snapshots: the policy's keep rules always leave work for forget
		if _, se, code := lr.r(bcmd.Args...); code != 0 {
			t.Fatalf("seed backup exit %d: %s", code, firstLine(se))
		}
	}
	snaps, err := e.w.Snapshots(e.ctx, dev(id))
	if err != nil || len(snaps) == 0 {
		t.Fatalf("Snapshots = %d, %v", len(snaps), err)
	}
	lr.snap = snaps[0].ID
	lr.file = snapPath(tree) + "/big.bin"
	return lr
}

// leaveALockedDump starts `restic dump` of the big file with its stdout pipe never read, so restic
// blocks holding its lock, waits for the lock object, then kills it as `systemctl stop` or a crash
// does: the lock object stays in the repository.
func (lr *plcLiveRepo) leaveALockedDump(t *testing.T) {
	t.Helper()
	args := append(append([]string{"dump"}, lr.admin...), lr.snap, lr.file)
	cmd := exec.Command(lr.bin, args...)
	cmd.Env = append(os.Environ(), lr.env...)
	if _, err := cmd.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for lockObjects(t, lr.remote) == 0 {
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatal("the dump never took its lock")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if n := lockObjects(t, lr.remote); n != 1 {
		t.Fatalf("%d lock objects after the kill, want the killed dump's one", n)
	}
}

// TestLivePLCStaleLockMeasurement is the measurement of item 1a. A killed dump's lock object stays; the
// worker's retention step then meets it on every forget (restic 0.19.1 takes the exclusive lock for
// `forget --dry-run` too) and defers; the third deferral runs the unlock (lockDeferralLimit). The test
// pins that sequence and logs the numbers: wall time of each step, the --retry-lock wait, and how long
// the lock stood. Time between steps is advanced by the longest retry delay (60 minutes) with a clock
// offset: the real wait is 15 to 60 minutes per retry (retryDeferred), so the lock stands 30 to 120
// minutes after the first deferral plus the retry-lock waits.
func TestLivePLCStaleLockMeasurement(t *testing.T) {
	lr := newPLCLiveRepo(t)
	e := lr.e
	var offset atomic.Int64
	e.w.clock = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	lr.leaveALockedDump(t)

	// What restic itself does with that lock.
	for _, c := range []struct {
		name string
		args []string
	}{
		{"stats (the usage refresh)", []string{"stats", "--mode", "raw-data"}},
		{"forget --dry-run", []string{"forget", "--dry-run", "--host", lr.id, "--keep-last", "1"}},
		{"prune --dry-run", []string{"prune", "--dry-run"}},
		{"check", []string{"check"}},
	} {
		start := time.Now()
		_, se, code := lr.r(c.args...)
		t.Logf("live: %s on a repository holding a killed dump's lock: exit %d in %v (%s)", c.name, code, time.Since(start).Round(100*time.Millisecond), firstLine(se))
	}
	if _, _, code := lr.r("stats", "--mode", "raw-data"); code != 0 {
		t.Fatalf("stats exit %d: a non-exclusive reader is meant to coexist with the lock", code)
	}
	if _, _, code := lr.r("forget", "--dry-run", "--host", lr.id, "--keep-last", "1"); code != 11 {
		t.Fatalf("forget --dry-run exit %d, want 11 (locked)", code)
	}

	lockAt := time.Now()
	for step := 1; step <= 3; step++ {
		start := time.Now()
		rep, err := e.w.RetentionStep(e.ctx)
		wall := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("live: retention step %d: %+v in %v; locks left %d", step, rep, wall.Round(100*time.Millisecond), lockObjects(t, lr.remote))
		wantUnlock := step == 3
		if rep.Deferred != 1 || (rep.Unlocks == 1) != wantUnlock || rep.Failed != 0 {
			t.Fatalf("step %d report = %+v: want one deferral%s and no failure", step, rep, map[bool]string{true: " then the unlock", false: ""}[wantUnlock])
		}
		if left := lockObjects(t, lr.remote); (left == 0) != wantUnlock {
			t.Fatalf("step %d: %d locks left, want the lock %s", step, left, map[bool]string{true: "gone", false: "still there"}[wantUnlock])
		}
		ms := e.sched(lr.id)
		if !wantUnlock {
			if ms.DeferredCount != step {
				t.Fatalf("step %d: deferred_count = %d", step, ms.DeferredCount)
			}
			if ms.NextForgetAfter == nil {
				t.Fatalf("step %d: forget not pushed to a retry time", step)
			}
			t.Logf("live: step %d pushed the retry %v out (15 to 60 minutes by design)", step, ms.NextForgetAfter.Sub(e.w.clock()).Round(time.Minute))
			offset.Add(int64(61 * time.Minute))
		}
	}
	t.Logf("live: measured: 3 steps (2 retries) cleared the lock; real time: %v of work plus 2 retry delays of 15 to 60 minutes (30 to 120 minutes)", time.Since(lockAt).Round(time.Second))
	if _, _, code := lr.r("forget", "--dry-run", "--host", lr.id, "--keep-last", "1"); code != 0 {
		t.Fatalf("forget --dry-run exit %d after the unlock", code)
	}
}

// slowWriter blocks every Write until release is closed (a browser that stopped reading), then
// fails.
type slowWriter struct {
	got     atomic.Int64
	release chan struct{}
}

func (s *slowWriter) Write(p []byte) (int, error) {
	s.got.Add(int64(len(p)))
	<-s.release
	return 0, errors.New("released")
}

// TestLivePLCDrainRemovesTheLockOfACutDownload: a real download blocked on its browser holds restic's
// lock. The shutdown (Loop's context is done) closes the browser's connection at the end of the grace
// period: the write fails, the worker stops restic (killed on Windows, which leaves the lock object) and
// the download ends in an error; Drain then removes the lock with `restic unlock`. Without the change
// the lock object was still in the repository after Drain (until three scheduler deferrals).
func TestLivePLCDrainRemovesTheLockOfACutDownload(t *testing.T) {
	lr := newPLCLiveRepo(t)
	e := lr.e
	sw := &slowWriter{release: make(chan struct{})}
	errc := make(chan error, 1)
	go func() {
		_, err := e.w.Dump(e.ctx, adminpath.DumpRequest{DeviceRequest: dev(lr.id), SnapshotID: lr.snap, Paths: []string{lr.file}}, sw)
		errc <- err
	}()
	deadline := time.Now().Add(60 * time.Second)
	for lockObjects(t, lr.remote) == 0 || sw.got.Load() == 0 {
		if time.Now().After(deadline) {
			close(sw.release)
			t.Fatal("the download never took its lock")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n := lockObjects(t, lr.remote); n != 1 {
		t.Fatalf("%d locks while the download streams, want 1", n)
	}
	e.w.stopping.Store(true) // Loop: its context is done
	close(sw.release)        // adminpath.Serve: the grace period ended and the connection was closed
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("the cut download returned no error")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the cut download never returned")
	}
	t.Logf("live: locks left by the cut download before Drain: %d", lockObjects(t, lr.remote))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	e.w.Drain(ctx)
	t.Logf("live: Drain unlocking the cut download's repository took %v", time.Since(start).Round(100*time.Millisecond))
	if n := lockObjects(t, lr.remote); n != 0 {
		t.Fatalf("%d lock objects left in the repository after Drain", n)
	}
	var unlocks int
	for _, r := range e.consoleRuns(lr.id) {
		if r.Kind == "unlock" && r.Outcome == string(restic.OutcomeSuccess) {
			unlocks++
		}
	}
	if unlocks != 1 || strings.Contains(e.logs.String(), lr.file) {
		t.Fatalf("unlock runs = %d (want 1), or the log names the path", unlocks)
	}
}
