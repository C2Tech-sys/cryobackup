package maintain

import (
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/policy"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// TestLiveRetentionPass (P23-RET, ADR 0034) runs one retention step with the real restic 0.19.1
// and rclone 1.75.1 against a temp repository behind the worker's rclone: admin path:
//
//	CRYO_RESTIC=<restic> CRYO_RCLONE=<rclone> go test -count=1 -run TestLiveRetentionPass -v ./internal/console/maintain
//
// It seeds the device repository with snapshots spanning the policy's keep windows (backup
// --time), computes what forget must remove with an independent `restic forget --dry-run`
// (flags written out here, not through the worker's builder), runs one step and checks: forget
// removed exactly that set, prune exit 0 with its numbers parsed, check ok, no lock left, and one
// runs row per operation. It logs the prune wall time (the seed of lab item L-PRUNE-1).
func TestLiveRetentionPass(t *testing.T) {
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
	// Real time for the worker: the guard compares snapshot times with now, and the
	// "restic run finished" lines then carry real elapsed times.
	e.w.clock = time.Now
	e.onlyDevice(e.esc)
	id := e.esc
	if res, err := e.w.Init(e.ctx, adminpath.InitRequest{DeviceRequest: dev(id)}); err != nil || !res.Created {
		t.Fatalf("Init = %+v, %v", res, err)
	}

	pol, _, _, err := e.st.EffectivePolicyFor(e.ctx, store.ScopeAll(), id)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := policy.Resolve(pol.Retention)
	if err != nil {
		t.Fatal(err)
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
	r := func(args ...string) (string, string, int) {
		full := append(append([]string{args[0]}, admin...), args[1:]...) // global options before any path
		return agentRestic(t, resticBin, env, full...)
	}

	// Seed: two snapshots a day (01:00 and 13:00 local) on days 2, 3 and 4 before now (inside
	// keep-within 14d: all kept) and on days 40, 41 and 42 before now (outside keep-within; the
	// keep-daily rule keeps the newest of each day). Each backup writes new random bytes, so the
	// removed snapshots leave unreferenced data for prune.
	tree := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "stable.txt"), []byte("stable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bcmd, err := restic.Backup(restic.BackupOptions{Common: restic.Common{}, Host: id, Roots: []string{tree}})
	if err != nil {
		t.Fatal(err)
	}
	today := time.Now().Truncate(24 * time.Hour)
	var times []time.Time
	for _, d := range []int{42, 41, 40, 4, 3, 2} {
		day := today.AddDate(0, 0, -d)
		times = append(times, day.Add(time.Hour), day.Add(13*time.Hour))
	}
	for i, at := range times {
		blob := make([]byte, 256<<10)
		_, _ = rand.Read(blob)
		if err := os.WriteFile(filepath.Join(tree, "data.bin"), blob, 0o644); err != nil {
			t.Fatal(err)
		}
		args := append([]string{bcmd.Args[0], "--time", at.Local().Format("2006-01-02 15:04:05")}, bcmd.Args[1:]...)
		if _, se, code := r(args...); code != 0 {
			t.Fatalf("seed backup %d exit %d: %s", i, code, firstLine(se))
		}
	}
	before := liveSnapshotIDs(t, r)
	if len(before) != len(times) {
		t.Fatalf("seeded %d snapshots, repository lists %d", len(times), len(before))
	}

	// The independent expectation.
	fargs := []string{"forget", "--json", "--dry-run", "--host", id, "--group-by", "host,paths"}
	for _, k := range []struct {
		flag string
		n    int
	}{{"--keep-last", rules.KeepLast}, {"--keep-hourly", rules.KeepHourly}, {"--keep-daily", rules.KeepDaily},
		{"--keep-weekly", rules.KeepWeekly}, {"--keep-monthly", rules.KeepMonthly}, {"--keep-yearly", rules.KeepYearly}} {
		if k.n > 0 {
			fargs = append(fargs, k.flag, strconv.Itoa(k.n))
		}
	}
	fargs = append(fargs, "--keep-within", rules.KeepWithin)
	for _, tag := range rules.KeepTags {
		fargs = append(fargs, "--keep-tag", tag)
	}
	so, se, code := r(fargs...)
	if code != 0 {
		t.Fatalf("independent forget --dry-run exit %d: %s", code, firstLine(se))
	}
	groups, err := restic.DecodeForget(strings.NewReader(so))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, g := range groups {
		for _, s := range g.Remove {
			want[s.ID] = true
		}
	}
	if len(want) == 0 || len(want)*100 > len(before)*guardMaxRemovePercent {
		t.Fatalf("the seed does not exercise forget under the guard: policy %+v removes %d of %d", rules, len(want), len(before))
	}
	t.Logf("live: policy keep %+v; seeded %d snapshots; independent dry run removes %d", rules, len(before), len(want))

	start := time.Now()
	rep, err := e.w.RetentionStep(e.ctx)
	wall := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("live: retention step %+v in %v", rep, wall.Round(time.Millisecond))
	if rep.Started != 1 || rep.Forgets != 1 || rep.Prunes != 1 || rep.Checks != 1 || rep.Failed != 0 || rep.GuardRefused != 0 || rep.Removed != len(want) {
		t.Fatalf("report = %+v, want forget (removing %d), prune and check", rep, len(want))
	}

	after := liveSnapshotIDs(t, r)
	var gone []string
	for sid := range before {
		if !after[sid] {
			gone = append(gone, sid)
		}
	}
	sort.Strings(gone)
	if len(gone) != len(want) {
		t.Fatalf("forget removed %d snapshots, the independent dry run said %d", len(gone), len(want))
	}
	for _, sid := range gone {
		if !want[sid] {
			t.Fatalf("forget removed %s, which the independent dry run kept", sid[:8])
		}
	}

	runs := map[string]store.Run{}
	for _, rr := range e.consoleRuns(id) {
		if _, dup := runs[rr.Kind]; dup {
			t.Fatalf("two %s runs", rr.Kind)
		}
		runs[rr.Kind] = rr
	}
	for _, k := range []string{"forget", "prune", "check"} {
		rr, ok := runs[k]
		if !ok || rr.Outcome != "success" || rr.Trigger != "schedule" || rr.ResticExitCode == nil || *rr.ResticExitCode != 0 {
			t.Fatalf("%s run = %+v", k, rr)
		}
	}
	if _, ok := runs["unlock"]; ok {
		t.Fatal("an unlock ran after operations that all exited 0")
	}
	var fs forgetStats
	if err := json.Unmarshal(runs["forget"].Stats, &fs); err != nil || fs.Removed != len(want) || fs.Snapshots != len(before) || fs.Guard != guardPassed {
		t.Fatalf("forget stats = %s, %v", runs["forget"].Stats, err)
	}
	var ps pruneStats
	if err := json.Unmarshal(runs["prune"].Stats, &ps); err != nil || ps.RemainingBlobs == 0 || ps.TotalPruneBlobs == 0 {
		t.Fatalf("prune stats = %s, %v (want the parsed summary, with something pruned)", runs["prune"].Stats, err)
	}
	var cs checkStats
	if err := json.Unmarshal(runs["check"].Stats, &cs); err != nil || !cs.SummarySeen || cs.NumErrors != 0 || cs.BrokenPacks != 0 {
		t.Fatalf("check stats = %s, %v", runs["check"].Stats, err)
	}
	if so, se, code := r("list", "locks", "--no-lock"); code != 0 || strings.TrimSpace(so) != "" {
		t.Fatalf("locks left: exit %d, %d lines (%s)", code, len(strings.Fields(so)), firstLine(se))
	}
	ms := e.sched(id)
	if ms.NextForgetAfter == nil || ms.NextPruneAfter == nil || ms.NextCheckAfter == nil || ms.LeaseHolder != "" {
		t.Fatalf("schedule = %+v", ms)
	}
	t.Logf("live: prune stats %s", runs["prune"].Stats)
	t.Logf("live: L-PRUNE-1 seed: prune wall time %s ms (repository of %d snapshots, %d removed); peak RSS not measured",
		elapsedOf(e.logs.String(), "prune"), len(before), len(want))
	if strings.Contains(e.logs.String(), filepath.ToSlash(tree)) || strings.Contains(e.logs.String(), tree) {
		t.Fatal("the seed tree's path reached the worker log")
	}
}

func liveSnapshotIDs(t *testing.T, r func(args ...string) (string, string, int)) map[string]bool {
	t.Helper()
	so, se, code := r("snapshots", "--json", "--no-lock")
	if code != 0 {
		t.Fatalf("snapshots exit %d: %s", code, firstLine(se))
	}
	snaps, err := restic.DecodeSnapshots(strings.NewReader(so))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, s := range snaps {
		out[s.ID] = true
	}
	return out
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// elapsedOf returns the elapsed_ms of the worker's "restic run finished" line for kind.
func elapsedOf(logs, kind string) string {
	re := regexp.MustCompile(`"elapsed_ms":(\d+)`) // logx writes JSON lines
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "restic run finished") && strings.Contains(line, `"kind":"`+kind+`"`) {
			if m := re.FindStringSubmatch(line); m != nil {
				return m[1]
			}
		}
	}
	return "?"
}
