package updater

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

// fakeRunner records the programs run and answers from a script. A program
// is recorded by its file name (exeName), whichever separator its path uses.
type fakeRunner struct {
	mu     sync.Mutex
	calls  [][]string
	answer func(name string, args []string) (int, error)
}

func (r *fakeRunner) Run(_ context.Context, timeout time.Duration, name string, args ...string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if timeout <= 0 {
		return -1, errors.New("no time limit")
	}
	r.calls = append(r.calls, append([]string{exeName(name)}, args...))
	if r.answer != nil {
		return r.answer(name, args)
	}
	return 0, nil
}

// exeName is the file name of a program path, split at both separators:
// filepath.Base splits at "/" only off Windows, so a Windows path such as
// C:\Windows\System32\msiexec.exe stays whole there.
func exeName(path string) string {
	return path[strings.LastIndexAny(path, `\/`)+1:]
}

// msiexecCalls is every msiexec call as "<verb> <package file>".
func (r *fakeRunner) msiexecCalls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, c := range r.calls {
		if c[0] == "msiexec.exe" {
			out = append(out, c[1]+" "+filepath.Base(c[2]))
		}
	}
	return out
}

type fakeService struct {
	stops, starts int
}

func (s *fakeService) Stop(context.Context) error  { s.stops++; return nil }
func (s *fakeService) Start(context.Context) error { s.starts++; return nil }

// handedOff is a fixture past its hand-off, with the guard's options.
func handedOff(t *testing.T) (*fixture, *fakeRunner, *fakeService, InstallOptions) {
	t.Helper()
	f := newFixture(t)
	f.toInstalling()
	r := &fakeRunner{}
	svc := &fakeService{}
	o := InstallOptions{
		Paths: f.paths, Runner: r, Tasks: f.tasks, Service: svc, Msiexec: filepath.Join(systemDir(), "msiexec.exe"),
		Clock: f.clock.Now, Event: f.ev.add, BusyWait: time.Millisecond, Sleep: sleepClock(f),
	}
	return f, r, svc, o
}

func TestUpdateInstallRecordsItsResultInTheRecord(t *testing.T) {
	for _, c := range []struct {
		code  int
		phase Phase
	}{{0, PhaseInstalled}, {3010, PhaseInstalled}, {1603, PhaseInstallFailed}} {
		f, r, _, o := handedOff(t)
		r.answer = func(string, []string) (int, error) { return c.code, nil }
		h := f.record()
		if err := RunInstall(context.Background(), o, h.ID); err != nil {
			t.Fatal(err)
		}
		want := []string{"msiexec.exe", "/i", h.MSI, "/qn", "/norestart", "/l*v", f.paths.installLog(testTarget)}
		if len(r.calls) != 1 || !slices.Equal(r.calls[0], want) {
			t.Fatalf("calls %q, want %q", r.calls, want)
		}
		got := f.record()
		if got.Phase != c.phase || got.InstallExitCode == nil || *got.InstallExitCode != c.code {
			t.Fatalf("exit %d: record %+v", c.code, got)
		}
	}
}

func TestUpdateInstallWaitsOutAnotherInstallation(t *testing.T) {
	f, r, _, o := handedOff(t)
	n := 0
	r.answer = func(string, []string) (int, error) {
		n++
		if n < 3 {
			return exitInstallBusy, nil
		}
		return 0, nil
	}
	if err := RunInstall(context.Background(), o, f.record().ID); err != nil {
		t.Fatal(err)
	}
	if f.record().Phase != PhaseInstalled || n != 3 {
		t.Fatalf("phase %s after %d calls", f.record().Phase, n)
	}
}

func TestUpdateInstallRefusesAStagedFileThatChanged(t *testing.T) {
	f, r, _, o := handedOff(t)
	if err := os.WriteFile(f.record().MSI, []byte("swapped"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RunInstall(context.Background(), o, f.record().ID); err != nil {
		t.Fatal(err)
	}
	h := f.record()
	if len(r.calls) != 0 || h.Phase != PhaseInstallFailed || *h.InstallExitCode != -1 {
		t.Fatalf("calls %q record %+v: a changed MSI must not be installed", r.calls, h)
	}
}

// The install task acts only on its own hand-off, in installing.
func TestUpdateInstallActsOnlyOnItsOwnHandoff(t *testing.T) {
	f, r, _, o := handedOff(t)
	if err := RunInstall(context.Background(), o, "00000000000000ff"); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 0 || f.record().Phase != PhaseInstalling {
		t.Fatal("a task with another hand-off's id ran msiexec")
	}
	// The new version confirmed itself while msiexec was still returning:
	// the install task's result does not overwrite confirmed.
	r.answer = func(string, []string) (int, error) {
		f.setPhase(PhaseConfirmed, nil)
		return 0, nil
	}
	if err := RunInstall(context.Background(), o, f.record().ID); err != nil {
		t.Fatal(err)
	}
	if f.record().Phase != PhaseConfirmed {
		t.Fatalf("phase %s: the install task overwrote a confirmation", f.record().Phase)
	}
	f2 := newFixture(t)
	if err := RunInstall(context.Background(), InstallOptions{Paths: f2.paths, Runner: r, Tasks: f2.tasks}, "00000000000000ff"); err != nil {
		t.Fatal(err)
	}
}

func TestGuardBeforeTheDeadlineAndWhenConfirmed(t *testing.T) {
	ctx := context.Background()
	t.Run("before the deadline (the boot trigger)", func(t *testing.T) {
		f, r, svc, o := handedOff(t)
		f.clock.Add(20 * time.Minute)
		out, err := RunGuard(ctx, o, f.record().ID)
		if out != GuardEarly || err != nil || len(r.calls) != 0 || svc.stops != 0 {
			t.Fatalf("%s, %v, calls %q", out, err, r.calls)
		}
		if len(f.tasks.live()) != 2 || f.record().Phase != PhaseInstalling {
			t.Fatal("the tasks and the record must stay before the deadline")
		}
	})
	t.Run("confirmed, after the deadline", func(t *testing.T) {
		f, r, svc, o := handedOff(t)
		f.setPhase(PhaseConfirmed, nil)
		f.clock.Add(2 * time.Hour)
		out, err := RunGuard(ctx, o, f.record().ID)
		if out != GuardConfirmed || err != nil || len(r.calls) != 0 || svc.stops != 0 {
			t.Fatalf("%s, %v, calls %q", out, err, r.calls)
		}
	})
	t.Run("no hand-off", func(t *testing.T) {
		f := newFixture(t)
		f.tasks.defs = map[string]TaskDef{TaskGuard: {}, TaskInstall: {}}
		r := &fakeRunner{}
		out, err := RunGuard(ctx, InstallOptions{Paths: f.paths, Runner: r, Tasks: f.tasks, Service: &fakeService{}}, "00000000000000ff")
		if out != GuardNothing || err != nil || len(r.calls) != 0 || len(f.tasks.live()) != 0 {
			t.Fatalf("%s, %v, tasks %v", out, err, f.tasks.live())
		}
	})
}

func TestGuardRollsBackAnUnconfirmedUpdate(t *testing.T) {
	cases := []struct {
		name       string
		phase      Phase
		wantReason api.UpdateReason
		wantExit   *int
	}{
		{"not confirmed (installed, never checked in)", PhaseInstalled, api.UpdateReasonNotConfirmed, nil},
		{"not confirmed (the install task never reported)", PhaseInstalling, api.UpdateReasonNotConfirmed, nil},
		{"install failed and the old agent never cleared it", PhaseInstallFailed, api.UpdateReasonInstallFailed, ptr(1603)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, r, svc, o := handedOff(t)
			switch c.phase {
			case PhaseInstalled:
				f.setPhase(PhaseInstalled, func(h *Handoff) { h.InstallExitCode = ptr(0) })
			case PhaseInstallFailed:
				f.installFailed(1603)
			}
			r.answer = func(_ string, args []string) (int, error) {
				if args[0] == "/x" && c.phase != PhaseInstalled {
					return exitUnknownProduct, nil // the new version never got installed
				}
				return 0, nil
			}
			id := f.record().ID
			f.clock.Add(31 * time.Minute)
			out, err := RunGuard(context.Background(), o, id)
			if out != GuardRolledBack || err != nil {
				t.Fatalf("%s, %v", out, err)
			}
			h := f.record()
			want := []string{"/x " + filepath.Base(h.MSI), "/i " + filepath.Base(h.RollbackMSI)}
			if got := r.msiexecCalls(); !slices.Equal(got, want) {
				t.Fatalf("msiexec calls %q, want %q", got, want)
			}
			for _, call := range r.calls {
				if !slices.Contains(call, "/qn") || !slices.Contains(call, "/norestart") || !slices.Contains(call, "/l*v") {
					t.Fatalf("an msiexec call without /qn /norestart /l*v: %q", call)
				}
				if slices.ContainsFunc(call, func(a string) bool { return strings.HasPrefix(strings.ToUpper(a), "TOKEN=") }) {
					t.Fatal("the reinstall carries a token")
				}
			}
			if svc.stops != 1 || svc.starts != 1 {
				t.Fatalf("service stops %d starts %d", svc.stops, svc.starts)
			}
			if h.Phase != PhaseRolledBack || h.Reason != c.wantReason || h.GuardAttempts != 1 {
				t.Fatalf("record %+v", h)
			}
			if len(f.tasks.live()) != 0 || f.ev.count(EventRolledBack) != 1 {
				t.Fatalf("tasks %v events %v", f.tasks.live(), f.ev.ids())
			}
			// The restored agent reports it and clears the record.
			f.host.Release()
			f.restart(testRunning)
			f.u.Startup(context.Background())
			s := f.wantState(api.UpdateRolledBack, c.wantReason)
			if !sameExit(s.InstallExitCode, c.wantExit) {
				t.Fatalf("status %+v", *s)
			}
			if fileExists(f.paths.Handoff()) || f.host.isHeld() {
				t.Fatal("the rolled_back record is left, or the runs held")
			}
			// A second guard run (a task left behind) does nothing.
			if out, _ = RunGuard(context.Background(), o, id); out != GuardNothing || len(r.msiexecCalls()) != 2 {
				t.Fatalf("second guard run: %s", out)
			}
		})
	}
}

func ptr(i int) *int { return &i }

func TestGuardFailuresAreLoudAndBounded(t *testing.T) {
	t.Run("the rollback copy changed", func(t *testing.T) {
		f, r, _, o := handedOff(t)
		_ = os.WriteFile(f.record().RollbackMSI, []byte("swapped"), 0o600)
		f.clock.Add(31 * time.Minute)
		out, err := RunGuard(context.Background(), o, f.record().ID)
		if out != GuardFailed || err == nil || len(r.calls) != 0 || f.record().Phase != PhaseRollingBack {
			t.Fatalf("%s, %v, calls %q, phase %s", out, err, r.calls, f.record().Phase)
		}
		if f.ev.count(EventGuardFailed) != 1 {
			t.Fatalf("events %v", f.ev.ids())
		}
	})
	t.Run("the reinstall fails: retried by the next runs, then given up", func(t *testing.T) {
		f, r, _, o := handedOff(t)
		r.answer = func(_ string, args []string) (int, error) {
			if args[0] == "/i" {
				return 1603, nil
			}
			return 0, nil
		}
		id := f.record().ID
		f.clock.Add(31 * time.Minute)
		for i := 1; i <= maxGuardAttempts; i++ {
			out, err := RunGuard(context.Background(), o, id)
			if err == nil || (i < maxGuardAttempts && out != GuardFailed) || (i == maxGuardAttempts && out != GuardGaveUp) {
				t.Fatalf("attempt %d: %s, %v", i, out, err)
			}
			if i < maxGuardAttempts && (len(f.tasks.live()) != 2 || f.record().Phase != PhaseRollingBack) {
				t.Fatalf("attempt %d: the tasks and rolling_back must stay for the next run", i)
			}
			f.clock.Add(GuardRepeat)
		}
		h := f.record()
		if h.Phase != PhaseGuardFailed || h.GuardStep != "reinstall" || h.GuardExitCode != 1603 || h.Reason != api.UpdateReasonNotConfirmed {
			t.Fatalf("record %+v", h)
		}
		if len(f.tasks.live()) != 0 || f.ev.count(EventGuardFailed) != maxGuardAttempts {
			t.Fatalf("tasks %v events %v", f.tasks.live(), f.ev.ids())
		}
		if out, _ := RunGuard(context.Background(), o, id); out != GuardNothing {
			t.Fatalf("a run after giving up: %s", out)
		}
	})
}

func TestTaskXML(t *testing.T) {
	at := time.Date(2026, 12, 22, 15, 30, 0, 0, time.UTC)
	x := string(taskXML(TaskDef{
		Exe: `C:\ProgramData\CryoBackup\update\guard\cryo-agent-guard.exe`, Args: []string{"update-guard", "--state-dir", `C:\Program Data\x&y`},
		WorkDir: `C:\ProgramData\CryoBackup\update\guard`, At: at, AtBoot: true,
	}))
	for _, want := range []string{
		`<UserId>S-1-5-18</UserId>`, `<RunLevel>HighestAvailable</RunLevel>`,
		`<StartWhenAvailable>true</StartWhenAvailable>`, `<BootTrigger>`, `<TimeTrigger><StartBoundary>` + at.Local().Format("2006-01-02T15:04:05-07:00"),
		`<DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>`, `<ExecutionTimeLimit>PT2H</ExecutionTimeLimit>`,
		`<Command>C:\ProgramData\CryoBackup\update\guard\cryo-agent-guard.exe</Command>`,
		`<Arguments>update-guard --state-dir &#34;C:\Program Data\x&amp;y&#34;</Arguments>`,
	} {
		if !strings.Contains(x, want) {
			t.Errorf("task XML lacks %s:\n%s", want, x)
		}
	}
	if strings.Contains(x, "RegistrationTrigger") {
		t.Error("the guard task has a registration trigger")
	}
	in := string(taskXML(TaskDef{Exe: "a.exe", AtRegistration: true}))
	if !strings.Contains(in, "<RegistrationTrigger>") || strings.Contains(in, "BootTrigger") || strings.Contains(in, "TimeTrigger") {
		t.Errorf("install task XML:\n%s", in)
	}
	b := utf16File([]byte("<x>é</x>"))
	if b[0] != 0xFF || b[1] != 0xFE {
		t.Fatal("no UTF-16LE byte order mark")
	}
	u := make([]uint16, (len(b)-2)/2)
	for i := range u {
		u[i] = uint16(b[2+2*i]) | uint16(b[3+2*i])<<8
	}
	if string(utf16.Decode(u)) != "<x>é</x>" {
		t.Fatal("UTF-16 round trip")
	}
}

func TestSchTasksCommands(t *testing.T) {
	dir := t.TempDir()
	r := &fakeRunner{}
	// The program is the one the code resolves (System32 on Windows).
	s := SchTasks{Runner: r, XMLPath: func(task string) string { return filepath.Join(dir, "t.xml") }}
	if got, want := s.exe(), filepath.Join(systemDir(), "schtasks.exe"); got != want {
		t.Fatalf("schtasks resolves to %q, want %q", got, want)
	}
	if err := s.Create(context.Background(), TaskGuard, TaskDef{Exe: "x.exe", AtBoot: true}); err != nil {
		t.Fatal(err)
	}
	want := []string{"schtasks.exe", "/Create", "/TN", TaskGuard, "/XML", filepath.Join(dir, "t.xml"), "/F"}
	if !slices.Equal(r.calls[0], want) {
		t.Fatalf("%q, want %q", r.calls[0], want)
	}
	if fileExists(filepath.Join(dir, "t.xml")) {
		t.Fatal("the XML file is left")
	}
	// Delete: a task that is not there (delete fails, query fails) is gone.
	r.calls = nil
	r.answer = func(string, []string) (int, error) { return 1, nil }
	if err := s.Delete(context.Background(), TaskInstall); err != nil {
		t.Fatalf("delete of a missing task: %v", err)
	}
	if len(r.calls) != 2 || r.calls[1][1] != "/Query" {
		t.Fatalf("%q", r.calls)
	}
	// A task that exists and cannot be deleted is an error.
	r.answer = func(_ string, args []string) (int, error) {
		if args[0] == "/Query" {
			return 0, nil
		}
		return 1, nil
	}
	if err := s.Delete(context.Background(), TaskInstall); err == nil {
		t.Fatal("a failed delete of an existing task is not an error")
	}
	r.answer = func(string, []string) (int, error) { return 5, nil }
	if err := s.Create(context.Background(), TaskInstall, TaskDef{Exe: "x.exe"}); err == nil {
		t.Fatal("a failed create is not an error")
	}
}

func TestPublisherRuleIsTheRMMWrappersRule(t *testing.T) {
	mk := func(names ...pkix.AttributeTypeAndValue) *x509.Certificate {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{ExtraNames: names},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	cn := func(v string) pkix.AttributeTypeAndValue {
		return pkix.AttributeTypeAndValue{Type: asn1.ObjectIdentifier{2, 5, 4, 3}, Value: v}
	}
	o := func(v string) pkix.AttributeTypeAndValue {
		return pkix.AttributeTypeAndValue{Type: asn1.ObjectIdentifier{2, 5, 4, 10}, Value: v}
	}
	ou := func(v string) pkix.AttributeTypeAndValue {
		return pkix.AttributeTypeAndValue{Type: asn1.ObjectIdentifier{2, 5, 4, 11}, Value: v}
	}
	cases := []struct {
		cert      *x509.Certificate
		publisher string
		want      bool
	}{
		{mk(cn("C2 Technology Systems")), "C2 Technology Systems", true},
		{mk(cn("C2 Technology Systems")), "  c2 technology SYSTEMS ", true},
		{mk(o("C2 Technology Systems"), cn("Code Signing")), "C2 Technology Systems", true},
		{mk(cn("First"), cn("Second")), "Second", true},
		{mk(ou("C2 Technology Systems")), "C2 Technology Systems", false},
		{mk(cn("C2 Technology")), "C2 Technology Systems", false},
		{mk(cn("Straße")), "STRASSE", false},
		{mk(cn("\u212Aelvin")), "kelvin", false}, // the Kelvin sign is not K ordinally
		{mk(cn("Kelvin")), "", false},
	}
	for i, c := range cases {
		if got := publisherMatches(c.cert, c.publisher); got != c.want {
			t.Errorf("case %d (%v, %q): %v, want %v", i, subjectValues(c.cert.Subject), c.publisher, got, c.want)
		}
	}
	if publisherMatches(nil, "x") {
		t.Error("no certificate matches")
	}
}

// The fake runner names a program the same way on every OS (the Linux CI
// job runs these tests: filepath.Base keeps a backslash path whole there).
func TestExeNameSplitsAtBothSeparators(t *testing.T) {
	for in, want := range map[string]string{
		`C:\Windows\System32\msiexec.exe`:   "msiexec.exe",
		"/usr/bin/msiexec.exe":              "msiexec.exe",
		filepath.Join(systemDir(), "a.exe"): "a.exe",
		"schtasks.exe":                      "schtasks.exe",
	} {
		if got := exeName(in); got != want {
			t.Errorf("exeName(%q) = %q, want %q", in, got, want)
		}
	}
}
