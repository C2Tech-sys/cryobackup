package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/releases"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/logx"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// NameReleaseCheck is the release-check job (ADR 0041 decision 7, DH14).
const NameReleaseCheck = "release-check"

// DefaultReleaseCheckEvery is how often the releases directory is read: every 15 minutes, and
// once at start (the runner's first pass), and whenever Sig fires ("Scan now").
const DefaultReleaseCheckEvery = 15 * time.Minute

// ReleaseCheck registers the signed releases the operator copied into the releases directory
// (internal/console/releases.Scan) as agent_releases rows on channel pilot (store.RegisterRelease,
// audited). It is idempotent and never changes or deletes a registered release: a file whose
// version is registered with other bytes (signed again) is reported and ignored.
//
// A rejected file is logged as a WARN once per reason and content (Result.Fingerprint), not at every pass,
// with the file's id (ReleaseFileID) and reason code only: never its name, its contents or the
// directory's path. A file
// that is fixed or replaced is judged afresh. The memory of what was reported is this process's:
// a restart reports each problem once more.
//
// With Dir empty (updates off) the job does nothing and succeeds.
type ReleaseCheck struct {
	Store *store.Store
	Dir   string
	Keys  []release.PublicKey
	Log   *logx.Logger
	// Sig, when set, runs the job at once (the Releases page's "Scan now").
	Sig *Signal
	// Every overrides DefaultReleaseCheckEvery (tests).
	Every time.Duration

	mu       sync.Mutex
	reported map[string]string // file name -> what was last reported about it (reportKey)
}

// reportKey is what makes a report the same as the last one: the reason and the content's
// fingerprint together. A file that could not be read has an empty fingerprint, so the reason
// is what tells its reports apart; a changed reason or content is reported again.
func reportKey(reason, fingerprint string) string { return reason + "|" + fingerprint }

// Job returns the schedule for the runner.
func (j *ReleaseCheck) Job() Job {
	every := j.Every
	if every <= 0 {
		every = DefaultReleaseCheckEvery
	}
	out := Job{Name: NameReleaseCheck, Every: every, Run: j.Run}
	if j.Sig != nil {
		out.Signal = j.Sig.C()
	}
	return out
}

func (j *ReleaseCheck) log() *logx.Logger {
	if j.Log != nil {
		return j.Log
	}
	return logx.Default()
}

// Run makes one pass over the releases directory. It fails (and the runner records the class)
// only when the directory cannot be listed or the store cannot be written; a bad release file is
// a WARN, not a failure.
func (j *ReleaseCheck) Run(ctx context.Context) error {
	if j.Dir == "" {
		return nil
	}
	results, err := releases.Scan(j.Dir, j.Keys)
	if err != nil {
		j.log().Error("release check: the releases directory cannot be read", logx.Class(ClassIO))
		return &ClassError{Class: ClassIO, Err: err}
	}
	seen := make(map[string]bool, len(results))
	for _, r := range results {
		if err := ctx.Err(); err != nil {
			return err
		}
		seen[r.File] = true
		if !r.Accepted() {
			j.reportOnce(r.File, reportKey(r.Reason, r.Fingerprint), "release check: a release file was rejected", logx.Class(r.Reason))
			continue
		}
		rel := r.Release
		out, err := j.Store.RegisterRelease(ctx, store.ReleaseRegistration{Manifest: rel.Raw, Signature: rel.Signature, ArtifactRef: rel.ArtifactName})
		switch {
		case errors.Is(err, store.ErrInvalid):
			j.reportOnce(r.File, reportKey(releases.ReasonManifestInvalid, r.Fingerprint), "release check: a release file was rejected", logx.Class(releases.ReasonManifestInvalid))
			continue
		case err != nil:
			return &ClassError{Class: ClassStore, Err: err}
		}
		switch out {
		case store.ReleaseRegistered:
			j.forget(r.File)
			j.log().Info("release check: release registered on the pilot ring", logx.Str("version", rel.Manifest.Version), fileID(r.File))
		case store.ReleaseDiffers:
			j.reportOnce(r.File, reportKey("registered_differs", r.Fingerprint), "release check: a release file differs from the registered release of its version; the registered one is kept",
				logx.Str("version", rel.Manifest.Version), logx.Class("registered_differs"))
		default: // ReleaseKnown
			j.forget(r.File)
		}
	}
	j.mu.Lock()
	for f := range j.reported {
		if !seen[f] {
			delete(j.reported, f) // gone from the directory: a file of that name later is new
		}
	}
	j.mu.Unlock()
	return nil
}

// reportOnce logs a WARN for a file unless the same report (reportKey) was logged already.
func (j *ReleaseCheck) reportOnce(file, key, msg string, attrs ...logx.Attr) {
	j.mu.Lock()
	if j.reported == nil {
		j.reported = map[string]string{}
	}
	if prev, ok := j.reported[file]; ok && prev == key {
		j.mu.Unlock()
		return
	}
	j.reported[file] = key
	j.mu.Unlock()
	args := []any{fileID(file)}
	for _, a := range attrs {
		args = append(args, a)
	}
	j.log().Warn(msg, args...)
}

func (j *ReleaseCheck) forget(file string) {
	j.mu.Lock()
	delete(j.reported, file)
	j.mu.Unlock()
}

// fileID names a release file in a log line. logx refuses file names (a file name is client data
// everywhere else in the console), so the line carries the first 12 hex digits of the name's
// SHA-256 instead; ReleaseFileID gives the same id for a name, so the Releases page can show it
// next to the file.
func fileID(name string) logx.Attr { return logx.Hash("file_id", ReleaseFileID(name)) }

// ReleaseFileID is the id a release file's log lines carry (fileID).
func ReleaseFileID(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:6])
}
