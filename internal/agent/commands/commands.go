package commands

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/journal"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// Fixed reasons carried in command results (never free text).
const (
	ReasonNotImplementedM0 = "not_implemented_m0"
	ReasonUnknownCommand   = "unknown_command"
	ReasonInvalid          = "invalid"
	ReasonExpired          = "expired"
	ReasonSkippedRunning   = "skipped_running"
	ReasonNoRun            = "no_run"
	ReasonRunMismatch      = "run_mismatch"
	ReasonStartFailed      = "start_failed"
	ReasonFailed           = "failed"
	// ReasonRestoreActive: a restore is already running on this device (the
	// console allows one active device restore per device, ADR 0027).
	ReasonRestoreActive = "restore_active"
	// ReasonAlreadyRun: a restore with this request id has already run here;
	// a restore never runs twice, and never resumes after a restart.
	ReasonAlreadyRun = "already_run"
	// ReasonStopping: the agent is stopping and starts nothing new.
	ReasonStopping = "stopping"
	// ReasonSelfUpdateOff: update_agent reached an agent whose self-update
	// is off (no release key or publisher built in, a development build, or
	// a misbuilt agent; ADR 0041 decision 2).
	ReasonSelfUpdateOff = "self_update_off"
)

// Handlers is what the agent offers the executor. A nil handler makes the
// command fail with ReasonNotImplementedM0.
type Handlers struct {
	// BackupNow starts a backup that bypasses window and conditions. started is
	// false when it was skipped because a run is active (skip_if_running).
	BackupNow func(ctx context.Context) (started bool, err error)
	// CancelRun asks the run named by runID to stop. runID is the run_id of the
	// command; empty means the command named none (any active run). It reports
	// whether a run was stopped and, when not, why: ReasonNoRun (nothing is
	// running and the command named no run) or ReasonRunMismatch (the command
	// named a run that is not the active one, or that has finished).
	CancelRun func(ctx context.Context, runID string) (cancelled bool, reason string)
	// RefreshPolicy pulls the policy now.
	RefreshPolicy func(ctx context.Context) error
	// CheckIn sends a heartbeat now.
	CheckIn func(ctx context.Context) error
	// Restore accepts the restore request named by requestID and runs it on
	// its own goroutine, outside the executor (ADR 0027: the agent accepts the
	// command at once). It must return at once: accepted, or not and why
	// (ReasonRestoreActive, ReasonAlreadyRun, ReasonStopping). The executor
	// journals the answer like any result, so a restart re-runs only a command
	// whose answer was never journaled, and the handler refuses a request id
	// that already has a run.
	Restore func(ctx context.Context, requestID string) (accepted bool, reason string)
	// UpdateAgent is update_agent (ADR 0041 decision 4): check for the
	// release now, the attempt ignoring the update window. version is the
	// command's release; naming a version that rolled back here clears the
	// local record of it (the operator's Retry). It returns at once: started,
	// or not and why (ReasonSelfUpdateOff). The outcome travels in the
	// heartbeat, not in the command result.
	UpdateAgent func(ctx context.Context, version string) (started bool, reason string)
}

// Executor runs commands exactly once per id and records every result in the
// journal's command log, so a result lost on the wire is re-posted, never
// recomputed (architecture §6.1 "command executor").
type Executor struct {
	Journal  *journal.Journal
	Handlers Handlers
	// Clock is the device clock; nil means time.Now.
	Clock func() time.Time
	// Offset returns device minus server clock, used to judge expires_at
	// (server time); nil means zero.
	Offset func() time.Duration

	// unsaved holds the results the journal could not take, by command id: the
	// console delivers such a command again, and it must not run again (ADR
	// 0042: one try per Back up now). Only Execute uses it, on one goroutine.
	unsaved map[string]api.CommandResultRequest
}

// Execute runs one command and returns the result to post. A command id seen
// before is not run again: its stored result is returned (a command that was
// interrupted mid-run by a restart is run again, and the commands that can
// reach that state are idempotent). Nor is one whose result this process could
// not journal: storing the result is tried again instead. The returned error is
// only a journal failure.
func (e *Executor) Execute(ctx context.Context, cmd api.Command) (api.CommandResultRequest, error) {
	row, created, err := e.Journal.RecordCommand(ctx, cmd.ID, string(cmd.Type), cmd.Params)
	if err != nil {
		return api.CommandResultRequest{}, err
	}
	if !created && row.Status != journal.CommandReceived {
		return ResultFromRow(row), nil
	}

	res, ran := e.unsaved[cmd.ID]
	if !ran {
		res = e.run(ctx, cmd)
	}
	if err := e.Journal.FinishCommand(ctx, cmd.ID, string(res.Status), string(res.ErrorClass), res.Result); err != nil {
		if e.unsaved == nil {
			e.unsaved = map[string]api.CommandResultRequest{}
		}
		e.unsaved[cmd.ID] = res
		return res, err
	}
	delete(e.unsaved, cmd.ID)
	return res, nil
}

// ResultFromRow rebuilds the result of a finished command-log entry.
func ResultFromRow(row journal.CommandRow) api.CommandResultRequest {
	res := api.CommandResultRequest{Status: api.CommandStatus(row.Status), ErrorClass: restic.ErrorClass(row.ErrorClass)}
	if row.Result != "" {
		res.Result = json.RawMessage(row.Result)
	}
	return res
}

func (e *Executor) now() time.Time {
	if e.Clock != nil {
		return e.Clock()
	}
	return time.Now()
}

func (e *Executor) run(ctx context.Context, cmd api.Command) api.CommandResultRequest {
	if err := cmd.Validate(); err != nil {
		return failed(ReasonInvalid)
	}
	if !cmd.ExpiresAt.IsZero() {
		serverNow := e.now()
		if e.Offset != nil {
			serverNow = serverNow.Add(-e.Offset())
		}
		if serverNow.After(cmd.ExpiresAt) {
			return failed(ReasonExpired)
		}
	}
	h := e.Handlers
	switch cmd.Type {
	case api.CommandBackupNow:
		if h.BackupNow == nil {
			return failed(ReasonNotImplementedM0)
		}
		started, err := h.BackupNow(ctx)
		switch {
		case err != nil:
			return failedClass(ReasonStartFailed, classOf(err))
		case !started:
			return succeeded(map[string]any{"started": false, "reason": ReasonSkippedRunning})
		}
		return succeeded(map[string]any{"started": true})
	case api.CommandCancel:
		if h.CancelRun == nil {
			return failed(ReasonNotImplementedM0)
		}
		runID, ok := cancelRunID(cmd.Params)
		if !ok {
			return failed(ReasonInvalid)
		}
		cancelled, why := h.CancelRun(ctx, runID)
		if cancelled {
			return succeeded(map[string]any{"cancelled": true})
		}
		if why != ReasonRunMismatch {
			why = ReasonNoRun // only the two fixed reasons ever reach the wire
		}
		return succeeded(map[string]any{"cancelled": false, "reason": why})
	case api.CommandRefreshPolicy:
		if h.RefreshPolicy == nil {
			return failed(ReasonNotImplementedM0)
		}
		if err := h.RefreshPolicy(ctx); err != nil {
			return failedClass(ReasonFailed, classOf(err))
		}
		return succeeded(nil)
	case api.CommandCheckIn:
		if h.CheckIn == nil {
			return failed(ReasonNotImplementedM0)
		}
		if err := h.CheckIn(ctx); err != nil {
			return failedClass(ReasonFailed, classOf(err))
		}
		return succeeded(nil)
	case api.CommandRestore:
		if h.Restore == nil {
			return failed(ReasonNotImplementedM0)
		}
		var p api.RestoreParams
		if err := json.Unmarshal(cmd.Params, &p); err != nil || p.Validate() != nil {
			return failed(ReasonInvalid)
		}
		accepted, why := h.Restore(ctx, p.RestoreRequestID)
		if accepted {
			return succeeded(map[string]any{"accepted": true})
		}
		switch why {
		case ReasonRestoreActive, ReasonAlreadyRun, ReasonStopping:
		default:
			why = ReasonFailed // only fixed reasons reach the wire
		}
		return failed(why)
	case api.CommandUpdateAgent:
		if h.UpdateAgent == nil {
			return failed(ReasonNotImplementedM0)
		}
		var p api.UpdateAgentParams
		if err := json.Unmarshal(cmd.Params, &p); err != nil || p.Validate() != nil {
			return failed(ReasonInvalid)
		}
		started, why := h.UpdateAgent(ctx, p.Version)
		if started {
			return succeeded(map[string]any{"check": "started"})
		}
		if why != ReasonSelfUpdateOff {
			why = ReasonFailed // only fixed reasons reach the wire
		}
		return failed(why)
	case api.CommandPause, api.CommandResume, api.CommandHold, api.CommandRestartService,
		api.CommandUninstall:
		// Journaled as failed, never silently dropped (milestones M1, M5, M6, M8, M11).
		return failed(ReasonNotImplementedM0)
	}
	return failed(ReasonUnknownCommand)
}

// cancelRunID reads the optional run_id of a cancel command. ok is false when
// the params are not an object, or run_id is present but not a non-empty
// string. A command with no params (or no run_id) yields "": cancel whatever
// run is active, as every cancel did before the console sent run_id.
func cancelRunID(params json.RawMessage) (runID string, ok bool) {
	if len(params) == 0 {
		return "", true
	}
	var p struct {
		RunID *string `json:"run_id"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return "", false
	}
	if p.RunID == nil {
		return "", true
	}
	return *p.RunID, *p.RunID != ""
}

func succeeded(result map[string]any) api.CommandResultRequest {
	return api.CommandResultRequest{Status: api.CommandSucceeded, Result: raw(result)}
}

func failed(reason string) api.CommandResultRequest {
	return failedClass(reason, restic.ClassUnknown)
}

func failedClass(reason string, class restic.ErrorClass) api.CommandResultRequest {
	return api.CommandResultRequest{
		Status: api.CommandFailed, ErrorClass: class,
		Result: raw(map[string]any{"reason": reason}),
	}
}

func raw(m map[string]any) json.RawMessage {
	if m == nil {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return b
}

// classOf maps an error to a class when the error knows one (the uplink's
// errors do), else unknown.
func classOf(err error) restic.ErrorClass {
	var c interface{ Class() restic.ErrorClass }
	if errors.As(err, &c) {
		if class := c.Class(); class != "" {
			return class
		}
	}
	return restic.ClassUnknown
}
