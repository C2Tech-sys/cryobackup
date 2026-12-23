package health

import (
	"context"
	"sync"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/releases"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ReleaseCheckJob is the release-check job's job_state row: jobs.NameReleaseCheck, which this
// package cannot import (jobs imports notify, whose tests import health); internal/console/cli's
// tests hold the two equal.
const ReleaseCheckJob = "release-check"

// ReasonRegisteredDiffers is a release file whose version is registered with other manifest or
// signature bytes (a build signed again under a version that is already out). release-check keeps
// the registered release and logs it; the Releases page lists the file as rejected for it.
const ReasonRegisteredDiffers = "registered_differs"

// Releases is the console's agent-update side (ADR 0041) as the health checks (C16, C16b), the
// admin API and the Releases page see it: one value, so the three cannot disagree. A nil
// *Releases is a console with updates off (no releases_dir): C16 then keeps its NotInBuild
// marker and every release route says updates_enabled false.
//
// The rejected files are what releases.Scan rejects, read again here because release-check
// (internal/console/jobs) keeps its verdicts to itself: serve calls Refresh after every pass of
// the job, so a page or an evaluation never hashes an MSI, and fixtures mode passes a canned Scan.
type Releases struct {
	// Scan reads the releases directory (releases.Scan over releases_dir and
	// release_public_keys). Required.
	Scan func() ([]releases.Result, error)
	// Store, when set, is read to tell an accepted file whose version is registered with other
	// bytes (ReasonRegisteredDiffers) from one that is the registered release.
	Store *store.Store
	// ScanNow runs release-check at once (the Releases page's "Scan now": jobs.ReleaseCheck.Sig).
	// Nil: the console cannot run it now (fixtures mode, which runs no job).
	ScanNow func()
	// Job, when set, replaces the release-check job_state row the evaluator read (fixtures mode,
	// which runs no job, gives a canned one). It returns nil for a job that never ran.
	Job func() *store.JobState
	// Clock stamps a scan; nil is time.Now.
	Clock func() time.Time

	// scanMu serialises scans, so a page that asks before release-check's first pass waits for a
	// scan in flight instead of starting a second one; mu guards last.
	scanMu sync.Mutex
	mu     sync.Mutex
	last   *ScanReport
}

// ScanReport is the newest scan of the releases directory.
type ScanReport struct {
	// At is when the scan ran (UTC).
	At time.Time
	// Unreadable: the directory could not be listed, so nothing is known about its files.
	Unreadable bool
	// Files counts the manifest files found; Rejected lists those that were not accepted, by file
	// name. Neither carries a host path or file contents.
	Files    int
	Rejected []RejectedFile
}

// RejectedFile is one release file the scan rejected.
type RejectedFile struct {
	// File is the manifest's file name, never a path.
	File string
	// Reason is a fixed code (internal/console/releases Reason*, or ReasonRegisteredDiffers);
	// Detail a sentence a person can act on.
	Reason, Detail string
}

func (r *Releases) now() time.Time {
	if r.Clock != nil {
		return r.Clock().UTC()
	}
	return time.Now().UTC()
}

// Refresh scans the releases directory now and keeps the report. serve calls it after every
// release-check pass.
func (r *Releases) Refresh(ctx context.Context) ScanReport {
	r.scanMu.Lock()
	defer r.scanMu.Unlock()
	return r.scan(ctx)
}

// scan reads the directory and keeps the report; the caller holds scanMu.
func (r *Releases) scan(ctx context.Context) ScanReport {
	rep := ScanReport{At: r.now()}
	results, err := r.Scan()
	if err != nil {
		rep.Unreadable = true
	}
	for _, res := range results {
		rep.Files++
		switch {
		case !res.Accepted():
			rep.Rejected = append(rep.Rejected, RejectedFile{File: res.File, Reason: res.Reason, Detail: res.Detail})
		case r.differs(ctx, res.Release):
			rep.Rejected = append(rep.Rejected, RejectedFile{File: res.File, Reason: ReasonRegisteredDiffers,
				Detail: "Release " + res.Release.Manifest.Version + " is registered already with other files; the registered one is kept. Give a new build its own version and sign it again."})
		}
	}
	r.mu.Lock()
	r.last = &rep
	r.mu.Unlock()
	return rep
}

// differs reports whether rel's version is registered with other manifest or signature bytes. A
// store that cannot be read says nothing: release-check judges it on its next pass.
func (r *Releases) differs(ctx context.Context, rel *releases.Release) bool {
	if r.Store == nil || rel == nil {
		return false
	}
	cur, err := r.Store.GetRelease(ctx, rel.Manifest.Version)
	if err != nil {
		return false
	}
	return string(cur.Manifest) != string(rel.Raw) || cur.Signature != rel.Signature
}

// Report is the newest scan; the first call scans when none ran yet (a console asked before
// release-check's first pass finished).
func (r *Releases) Report(ctx context.Context) ScanReport {
	if last := r.lastReport(); last != nil {
		return *last
	}
	r.scanMu.Lock()
	defer r.scanMu.Unlock()
	if last := r.lastReport(); last != nil { // a scan finished while this one waited
		return *last
	}
	return r.scan(ctx)
}

func (r *Releases) lastReport() *ScanReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// jobRow is release-check's job_state row: Job when set, else the row among rows (nil when the
// job never ran or the rows could not be read).
func (r *Releases) jobRow(rows []store.JobState, rerr error) *store.JobState {
	if r.Job != nil {
		return r.Job()
	}
	if rerr != nil {
		return nil
	}
	for i := range rows {
		if rows[i].Name == ReleaseCheckJob {
			return &rows[i]
		}
	}
	return nil
}

// Facts is C16's input: CheckedAt from release-check's newest run that read the directory,
// FailedClass when its newest run failed, Rejected when the newest scan rejected any file.
func (r *Releases) Facts(ctx context.Context, rows []store.JobState, rerr error) state.ReleaseFacts {
	var f state.ReleaseFacts
	if j := r.jobRow(rows, rerr); j != nil {
		switch j.LastStatus {
		case "error":
			f.FailedClass = j.LastErrorClass
			if f.FailedClass == "" {
				f.FailedClass = "error"
			}
		default: // ok; running and skipped keep the newest finish, which a running pass has not replaced yet
			if j.LastFinishedAt != nil {
				f.CheckedAt = state.Millis(j.LastFinishedAt.UnixMilli())
			}
		}
	}
	rep := r.Report(ctx)
	f.Rejected = len(rep.Rejected) > 0
	return f
}

// ReleaseCheckRun is release-check's newest run as the Releases page states it.
type ReleaseCheckRun struct {
	// Never: release-check has not run since this console's database was created.
	Never bool
	// At is the newest finish (UTC; zero when Never); Stale is true when it is older than
	// state.ReleaseCheckMaxAge, the C16b threshold, or in the future.
	At    time.Time
	Stale bool
	// FailedClass is the newest run's error class when it failed.
	FailedClass string
}

// LastRun is release-check's newest run from its job_state row (rows as Store.ListJobStates
// returned them), judged against now as C16b judges it.
func (r *Releases) LastRun(rows []store.JobState, rerr error, now time.Time) ReleaseCheckRun {
	j := r.jobRow(rows, rerr)
	if j == nil || j.LastFinishedAt == nil {
		out := ReleaseCheckRun{Never: true}
		if j != nil && j.LastStatus == "error" {
			out.FailedClass = j.LastErrorClass
		}
		return out
	}
	at := j.LastFinishedAt.UTC()
	out := ReleaseCheckRun{At: at, Stale: now.Sub(at) > state.ReleaseCheckMaxAge || at.After(now.Add(time.Minute))}
	if j.LastStatus == "error" {
		out.FailedClass = j.LastErrorClass
		if out.FailedClass == "" {
			out.FailedClass = "error"
		}
	}
	return out
}
