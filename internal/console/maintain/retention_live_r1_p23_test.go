package maintain

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/policy"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// TestLiveRetentionEmptyRepository (P23-R1) is the production case: a device whose repository
// exists (the agent initialised it) but holds no snapshot yet gets its first retention pass.
//
//	CRYO_RESTIC=<restic> CRYO_RCLONE=<rclone> go test -count=1 -run TestLiveRetentionEmptyRepository -v ./internal/console/maintain
//
// It records what restic 0.19.1 prints on stdout for `forget --dry-run --json` on that
// repository (independently, flags written out here), then runs one retention step and checks
// forget, prune and check all succeed (no failed row), the forget is the empty dry run only,
// and no lock is left.
func TestLiveRetentionEmptyRepository(t *testing.T) {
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
	e.newDevice()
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
		full := append(append([]string{args[0]}, admin...), args[1:]...)
		return agentRestic(t, resticBin, env, full...)
	}
	if n := len(liveSnapshotIDs(t, r)); n != 0 {
		t.Fatalf("the new repository lists %d snapshots", n)
	}

	// What restic prints for the empty forget, recorded verbatim (it cannot hold a path: it is
	// checked to be white space, null or [] before it is logged; otherwise only its length).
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
	so, se, code := r(fargs...)
	switch strings.TrimSpace(so) {
	case "", "null", "[]":
		t.Logf("live: restic forget --dry-run --json on a repository with no snapshot: exit %d, stdout %q (%d bytes)", code, so, len(so))
	default:
		t.Fatalf("live: empty forget printed %d bytes that are not white space, null or []", len(so))
	}
	if code != 0 {
		t.Fatalf("independent forget --dry-run exit %d: %s", code, firstLine(se))
	}
	if g, err := restic.DecodeForget(strings.NewReader(so)); err != nil || len(g) != 0 {
		t.Fatalf("DecodeForget(empty forget) = %v, %v", g, err)
	}

	rep, err := e.w.RetentionStep(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("live: retention step %+v", rep)
	if rep.Started != 1 || rep.Forgets != 1 || rep.Prunes != 1 || rep.Checks != 1 || rep.Failed != 0 || rep.GuardRefused != 0 || rep.Removed != 0 {
		t.Fatalf("report = %+v, want forget, prune and check, none failed", rep)
	}
	runs := map[string]store.Run{}
	for _, rr := range e.consoleRuns(id) {
		if rr.Kind == "init" {
			continue
		}
		if _, dup := runs[rr.Kind]; dup {
			t.Fatalf("two %s runs", rr.Kind)
		}
		runs[rr.Kind] = rr
	}
	for _, k := range []string{"forget", "prune", "check"} {
		rr, ok := runs[k]
		if !ok || rr.Outcome != "success" || rr.ErrorClass != "" || rr.ResticExitCode == nil || *rr.ResticExitCode != 0 {
			t.Fatalf("%s run = %+v", k, rr)
		}
		t.Logf("live: %s on the empty repository: outcome %s exit %d stats %s", k, rr.Outcome, *rr.ResticExitCode, rr.Stats)
	}
	if _, ok := runs["unlock"]; ok {
		t.Fatal("an unlock ran after operations that all exited 0")
	}
	var fs forgetStats
	if err := json.Unmarshal(runs["forget"].Stats, &fs); err != nil || fs.Snapshots != 0 || fs.Keep != 0 || fs.Remove != 0 ||
		fs.Removed != 0 || !fs.DryRunOnly || fs.Guard != guardPassed {
		t.Fatalf("forget stats = %s, %v", runs["forget"].Stats, err)
	}
	var cs checkStats
	if err := json.Unmarshal(runs["check"].Stats, &cs); err != nil || !cs.SummarySeen || cs.NumErrors != 0 || cs.BrokenPacks != 0 {
		t.Fatalf("check stats = %s, %v", runs["check"].Stats, err)
	}
	if n := len(e.callsOfLive(e.logs.String(), "forget")); n != 1 {
		t.Fatalf("%d forget runs in the worker log, want the dry run only", n)
	}
	if strings.Contains(e.logs.String(), "forget not run") || strings.Contains(e.logs.String(), `"class":"parse"`) {
		t.Fatalf("the worker logged a parse failure:\n%s", e.logs.String())
	}
	if so, se, code := r("list", "locks", "--no-lock"); code != 0 || strings.TrimSpace(so) != "" {
		t.Fatalf("locks left: exit %d, %d lines (%s)", code, len(strings.Fields(so)), firstLine(se))
	}
	ms := e.sched(id)
	if ms.LastForgetAt == nil || ms.NextForgetAfter == nil || ms.NextPruneAfter == nil || ms.NextCheckAfter == nil ||
		ms.LeaseHolder != "" || ms.ConsecutiveFailures != 0 {
		t.Fatalf("schedule = %+v", ms)
	}
	f, err := e.st.LoadDeviceFacts(e.ctx, store.ScopeAll(), id)
	if err != nil {
		t.Fatal(err)
	}
	if f.Maintenance == nil || f.Maintenance.LastForgetSuccessAt == 0 {
		t.Fatalf("forget-success time not set: %+v", f.Maintenance)
	}
}

// callsOfLive returns the worker's "restic run finished" log lines for kind.
func (e *tenv) callsOfLive(logs, kind string) []string {
	var out []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "restic run finished") && strings.Contains(line, `"kind":"`+kind+`"`) {
			out = append(out, line)
		}
	}
	return out
}
