package updater

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// The two scheduled tasks of the hand-off (ADR 0041 decisions 1 and 5). Both
// run as SYSTEM, outside the service and its job object, from the guard copy
// of the old agent executable, so neither depends on the new build.
const (
	// TaskInstall runs once, at once: "cryo-agent-guard.exe update-install".
	TaskInstall = "CryoBackup Update"
	// TaskGuard runs at the deadline and at every boot, and as soon as
	// possible after a missed start: "cryo-agent-guard.exe update-guard".
	TaskGuard = "CryoBackup Update Guard"
)

func taskFileTag(task string) string {
	if task == TaskGuard {
		return "guard"
	}
	return "install"
}

// Runner runs a program and returns its exit code. err is set only when the
// program could not be started or ran out of its time limit (then the code is
// -1). Production runs the real program (exec_windows.go); tests fake it.
type Runner interface {
	Run(ctx context.Context, timeout time.Duration, name string, args ...string) (exitCode int, err error)
}

// Tasks creates and deletes the hand-off's scheduled tasks.
type Tasks interface {
	// Create registers (or replaces) the task from its Task Scheduler XML.
	Create(ctx context.Context, name string, def TaskDef) error
	// Persist returns once the registered task would survive a power cut.
	Persist(name string) error
	// PersistInstall returns once what Windows Installer just did (files,
	// service, product registration) would survive a power cut.
	PersistInstall() error
	// Delete removes the task; a task that does not exist is not an error.
	Delete(ctx context.Context, name string) error
}

// TaskDef is what a task runs and when.
type TaskDef struct {
	// Exe and Args are the action. WorkDir is its working directory.
	Exe     string
	Args    []string
	WorkDir string
	// AtRegistration: run once, as soon as the task is registered.
	AtRegistration bool
	// At (non-zero): run at this time; AtBoot: run at every boot.
	At     time.Time
	AtBoot bool
	// RepeatEvery (non-zero, with At): run again at this interval after At,
	// for as long as the task exists, so one early or missed run does not
	// end it.
	RepeatEvery time.Duration
}

// GuardRepeat is the guard task's repetition after its deadline: it runs
// every GuardRepeat until the hand-off is resolved and the task deleted.
const GuardRepeat = 10 * time.Minute

// taskXML renders a TaskDef as a Task Scheduler 1.2 definition: principal
// SYSTEM (S-1-5-18) at the highest run level; start when available (a missed
// start runs as soon as possible); no battery or idle conditions; one
// instance at a time; two hours at most. The time trigger carries the local
// offset, so a change of the device's zone does not move it.
func taskXML(d TaskDef) []byte {
	var b strings.Builder
	esc := func(s string) string {
		var x strings.Builder
		_ = xml.EscapeText(&x, []byte(s))
		return x.String()
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-16"?>` + "\n")
	b.WriteString(`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">` + "\n")
	b.WriteString("  <RegistrationInfo><Description>CryoBackup agent self-update (ADR 0041). Removed by the agent when the update is done.</Description></RegistrationInfo>\n")
	b.WriteString("  <Triggers>\n")
	if d.AtRegistration {
		b.WriteString("    <RegistrationTrigger><Enabled>true</Enabled></RegistrationTrigger>\n")
	}
	if !d.At.IsZero() {
		// Whole seconds, rounded up: a trigger may fire at its boundary but
		// never before the instant it stands for.
		at := d.At.Local()
		if t := at.Truncate(time.Second); !t.Equal(at) {
			at = t.Add(time.Second)
		}
		rep := ""
		if d.RepeatEvery > 0 {
			rep = "<Repetition><Interval>PT" + strconv.Itoa(int(max(d.RepeatEvery, time.Minute)/time.Minute)) + "M</Interval><StopAtDurationEnd>false</StopAtDurationEnd></Repetition>"
		}
		b.WriteString("    <TimeTrigger>" + rep + "<StartBoundary>" + at.Format("2006-01-02T15:04:05-07:00") + "</StartBoundary><Enabled>true</Enabled></TimeTrigger>\n")
	}
	if d.AtBoot {
		b.WriteString("    <BootTrigger><Enabled>true</Enabled></BootTrigger>\n")
	}
	b.WriteString("  </Triggers>\n")
	b.WriteString(`  <Principals><Principal id="System"><UserId>S-1-5-18</UserId><RunLevel>HighestAvailable</RunLevel></Principal></Principals>` + "\n")
	b.WriteString("  <Settings>\n")
	for _, kv := range [][2]string{
		{"MultipleInstancesPolicy", "IgnoreNew"},
		{"DisallowStartIfOnBatteries", "false"},
		{"StopIfGoingOnBatteries", "false"},
		{"AllowHardTerminate", "true"},
		{"StartWhenAvailable", "true"},
		{"RunOnlyIfNetworkAvailable", "false"},
		{"AllowStartOnDemand", "true"},
		{"Enabled", "true"},
		{"Hidden", "false"},
		{"RunOnlyIfIdle", "false"},
		{"WakeToRun", "false"},
		{"ExecutionTimeLimit", "PT2H"},
		{"Priority", "5"},
	} {
		b.WriteString("    <" + kv[0] + ">" + kv[1] + "</" + kv[0] + ">\n")
	}
	b.WriteString("    <IdleSettings><StopOnIdleEnd>false</StopOnIdleEnd><RestartOnIdle>false</RestartOnIdle></IdleSettings>\n")
	b.WriteString("  </Settings>\n")
	b.WriteString(`  <Actions Context="System"><Exec>`)
	b.WriteString("<Command>" + esc(d.Exe) + "</Command>")
	if len(d.Args) > 0 {
		b.WriteString("<Arguments>" + esc(commandLine(d.Args)) + "</Arguments>")
	}
	if d.WorkDir != "" {
		b.WriteString("<WorkingDirectory>" + esc(d.WorkDir) + "</WorkingDirectory>")
	}
	b.WriteString("</Exec></Actions>\n</Task>\n")
	return []byte(b.String())
}

// commandLine joins arguments the way Windows programs split them (quotes
// around an argument with a space; the argument values here are fixed words
// and paths, never with a quote).
func commandLine(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " \t") {
			a = `"` + a + `"`
		}
		out[i] = a
	}
	return strings.Join(out, " ")
}

// utf16File encodes the XML as UTF-16LE with a byte order mark, the encoding
// schtasks.exe reads a /XML file in.
func utf16File(s []byte) []byte {
	u := utf16.Encode([]rune(string(s)))
	out := make([]byte, 2, 2+2*len(u))
	out[0], out[1] = 0xFF, 0xFE
	for _, c := range u {
		out = append(out, byte(c), byte(c>>8))
	}
	return out
}

// SchTasks is Tasks over schtasks.exe: "/Create /TN <name> /XML <file> /F"
// and "/Delete /TN <name> /F". The XML file is written to the protected update
// folder and removed again.
type SchTasks struct {
	Runner Runner
	// Exe is schtasks.exe; empty means %SystemRoot%\System32\schtasks.exe.
	Exe string
	// XMLPath returns where to write a task's XML file.
	XMLPath func(task string) string
}

const schtasksTimeout = 2 * time.Minute

func (s SchTasks) exe() string {
	if s.Exe != "" {
		return s.Exe
	}
	return filepath.Join(systemDir(), "schtasks.exe")
}

// Create registers the task.
func (s SchTasks) Create(ctx context.Context, name string, def TaskDef) error {
	path := s.XMLPath(name)
	if err := os.WriteFile(path, utf16File(taskXML(def)), 0o600); err != nil {
		return err
	}
	defer os.Remove(path)
	code, err := s.Runner.Run(ctx, schtasksTimeout, s.exe(), "/Create", "/TN", name, "/XML", path, "/F")
	if err != nil {
		return err
	}
	if code != 0 {
		return errors.New("updater: schtasks /Create exited " + strconv.Itoa(code))
	}
	return nil
}

// Persist writes the registered task to the disk.
func (s SchTasks) Persist(name string) error { return persistTask(name) }

// PersistInstall writes the system volume and the registry hives to the disk.
func (s SchTasks) PersistInstall() error { return persistInstall() }

// The two flushes, variables so that tests see them called.
var (
	flushTaskFile = syncFile
	flushHive     = flushRegistryKey
	flushVolume   = syncVolume
)

// persistTask puts a registered task on the disk: its definition file and the
// registry hive that holds its registration, which Windows otherwise writes
// some time later. The file is tried a few times: a scanner may hold it.
func persistTask(name string) error {
	path := filepath.Join(systemDir(), "Tasks", name)
	var err error
	for i := 0; i < 5; i++ {
		if i > 0 {
			time.Sleep(time.Duration(i) * writeRetryDelay)
		}
		if err = flushTaskFile(path); err == nil {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("updater: the task's file was not flushed: %w", err)
	}
	if err := flushHive(taskTree + `\` + name); err != nil {
		return fmt.Errorf("updater: the task's registration was not flushed: %w", err)
	}
	return nil
}

func persistInstall() error {
	return errors.Join(flushVolume(), flushHive(`SOFTWARE\Microsoft`), flushHive(`SYSTEM\CurrentControlSet\Services`))
}

// taskTree is where Task Scheduler keeps the tasks it knows, by name, below
// HKEY_LOCAL_MACHINE. A file in System32\Tasks without its entry here is no
// task: it never runs.
const taskTree = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\Schedule\TaskCache\Tree`

// Delete removes the task. schtasks has no "if it exists", so a failed
// delete is followed by a query: a task that is not there is gone.
func (s SchTasks) Delete(ctx context.Context, name string) error {
	code, err := s.Runner.Run(ctx, schtasksTimeout, s.exe(), "/Delete", "/TN", name, "/F")
	if err == nil && code == 0 {
		return nil
	}
	q, qerr := s.Runner.Run(ctx, schtasksTimeout, s.exe(), "/Query", "/TN", name)
	if qerr == nil && q != 0 {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("updater: schtasks /Delete exited " + strconv.Itoa(code))
}
