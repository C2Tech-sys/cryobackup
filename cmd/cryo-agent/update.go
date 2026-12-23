package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/config"
	"github.com/c2tech-sys/cryobackup/internal/agent/service"
	"github.com/c2tech-sys/cryobackup/internal/agent/updater"
)

// The two subcommands of the self-update's scheduled tasks (ADR 0041,
// internal/agent/updater). Task Scheduler runs them as SYSTEM from the guard
// copy of the old agent, update\guard\cryo-agent-guard.exe; they are not for
// an operator's prompt, so "help" does not list them.
//
//	update-install --state-dir D --handoff ID   msiexec /i the staged MSI; the result into update\handoff.json
//	update-guard   --state-dir D --handoff ID   at the deadline, every 10 minutes after and at boot:
//	                                            roll an unconfirmed update back
//
// Both act only on the hand-off record with that id (a task of an earlier
// hand-off does nothing).
//
// Both refuse a state directory whose update folders are not verified as
// SYSTEM + Administrators only: they run what those folders name as SYSTEM.

// updateTaskTimeout bounds one task run (the tasks' own limit is two hours).
const updateTaskTimeout = 90 * time.Minute

// What the task subcommands call (the cmd-layer tests replace them).
var (
	verifyUpdateDir  = config.VerifyDir
	runUpdateInstall = updater.RunInstall
	runUpdateGuard   = updater.RunGuard
)

func cmdUpdateTask(name string, args []string, stderr io.Writer) int {
	fs := newFlagSet(name, stderr)
	stateDir := fs.String("state-dir", "", "state directory (default %ProgramData%\\CryoBackup)")
	handoff := fs.String("handoff", "", "the hand-off id the task was registered for")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if !updater.IsHandoffID(*handoff) {
		fmt.Fprintln(stderr, "cryo-agent "+name+": --handoff <16 hex id> is required")
		return exitUsage
	}
	if *stateDir == "" {
		*stateDir = config.DefaultStateDir()
	}
	layout := config.Layout{Root: *stateDir}
	for _, d := range []string{layout.Root, layout.UpdateDir(), layout.UpdateStagingDir(), layout.UpdateCurrentDir(), layout.UpdateGuardDir()} {
		if err := verifyUpdateDir(d); err != nil {
			fmt.Fprintln(stderr, "cryo-agent "+name+": refused: an update folder is not verified as SYSTEM and Administrators only ("+err.Error()+")")
			return exitConfig
		}
	}
	paths := updater.Paths{Layout: layout}
	log, closeLog, err := updater.OpenLog(paths)
	if err != nil {
		fmt.Fprintln(stderr, "cryo-agent "+name+": the task log cannot be opened: "+err.Error())
		return exitConfig
	}
	defer closeLog()
	event := func(string, uint32, string) {}
	if el, err := openEventLog(); err == nil {
		defer el.Close()
		event = el.Log
	}
	o := updater.InstallOptions{
		Paths: paths, Runner: updater.ExecRunner{},
		Tasks:   updater.SchTasks{Runner: updater.ExecRunner{}, XMLPath: paths.TaskXML},
		Service: updater.SCM{Name: service.Name}, Log: log, Event: event,
	}
	ctx, stop := signalContext()
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, updateTaskTimeout)
	defer cancel()
	switch name {
	case "update-install":
		if err := runUpdateInstall(ctx, o, *handoff); err != nil {
			fmt.Fprintln(stderr, "cryo-agent update-install: "+err.Error())
			return exitConfig
		}
	default:
		out, err := runUpdateGuard(ctx, o, *handoff)
		fmt.Fprintln(stderr, "cryo-agent update-guard: "+string(out))
		if err != nil {
			fmt.Fprintln(stderr, "cryo-agent update-guard: "+err.Error())
			return exitConfig
		}
	}
	return exitOK
}
