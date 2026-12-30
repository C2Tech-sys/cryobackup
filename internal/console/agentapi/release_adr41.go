package agentapi

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/console/httpx"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/logx"
	"github.com/c2tech-sys/cryobackup/internal/release"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// The two release routes of ADR 0041 decision 7. Both answer "nothing to offer" while updates
// are off (Service.ReleasesDir empty): 204 for the release, 404 for an artifact.

// releaseArtifactPerMinute bounds the artifact requests of one device. An agent downloads one
// MSI per update and resumes a broken transfer with Range after a back-off, so a device asking
// more often than this is looping. Not an operator setting.
const releaseArtifactPerMinute = 6

// releaseArtifactWriteDeadline is how long one artifact response may take to write. The agent
// listener's WriteTimeout (server.WriteTimeout, 60 s) bounds every other response; an MSI of
// tens of MB on a slow customer line needs longer, so this response extends its own deadline.
// It stays bounded: a client that stalls longer is cut off, and the agent resumes with Range.
const releaseArtifactWriteDeadline = 30 * time.Minute

// handleRelease is GET /api/v1/agent/release?current=X.Y.Z (ADR 0041 decisions 3 and 8): the
// signed manifest of the device's target release when it is newer than the version the agent
// runs, else 204. current must be a release version: a development build never updates, so it
// gets 204. The manifest goes out as the exact bytes registered from the releases directory
// (api.ReleaseResponse.Manifest is []byte, base64 on the wire): re-encoding them would break the
// signature.
func (s *Service) handleRelease(w http.ResponseWriter, r *http.Request, d device) {
	if ok, wait := s.release.Allow(d.ID); s.limited(w, r, ok, wait) {
		return
	}
	if s.ReleasesDir == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	cur, err := release.ParseVersion(r.URL.Query().Get(api.QueryCurrentVersion))
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	rel, found, err := s.Store.AgentReleaseTarget(r.Context(), d.ID)
	if err != nil {
		s.Log.Error("release: target not read", logx.ID("device_id", d.ID), logx.Err(err))
		httpx.Problem(w, r, api.CodeInternal, 0)
		return
	}
	if !found {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	tv, err := release.ParseVersion(rel.Version)
	if err != nil || release.Compare(tv, cur) <= 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, api.ReleaseResponse{Version: rel.Version, Channel: api.Channel(rel.Channel),
		ResticVersion: rel.ResticVersion, Manifest: rel.Manifest, Signature: rel.Signature})
}

// handleReleaseArtifact is GET /api/v1/agent/release/artifact/{version}/{name}: the MSI of a
// registered release that is not withdrawn, and only when {name} is exactly the file name its
// manifest names. The file opened is releases_dir joined with that registered name, never a
// path taken from the URL, and only a regular file of the manifest's size is served. Range and
// If-Range work (http.ServeContent; the ETag is the MSI's SHA-256). Anything else is 404.
func (s *Service) handleReleaseArtifact(w http.ResponseWriter, r *http.Request, d device) {
	if ok, wait := s.releaseArtifact.Allow(d.ID); s.limited(w, r, ok, wait) {
		return
	}
	version, name := r.PathValue(api.PathValueVersion), r.PathValue(api.PathValueName)
	if s.ReleasesDir == "" || !release.IsRelease(version) || name == "" || strings.ContainsAny(name, `/\:`) || name != filepath.Base(name) {
		httpx.Problem(w, r, api.CodeNotFound, 0)
		return
	}
	rel, err := s.Store.GetRelease(r.Context(), version)
	switch {
	case errors.Is(err, store.ErrNotFound):
		httpx.Problem(w, r, api.CodeNotFound, 0)
		return
	case err != nil:
		s.Log.Error("release artifact: release not read", logx.ID("device_id", d.ID), logx.Err(err))
		httpx.Problem(w, r, api.CodeInternal, 0)
		return
	}
	if rel.Withdrawn() || rel.ArtifactRef != name {
		httpx.Problem(w, r, api.CodeNotFound, 0)
		return
	}
	m, err := release.ParseManifest(rel.Manifest)
	art, ok := m.MSI()
	if err != nil || !ok || art.Name != rel.ArtifactRef {
		s.Log.Error("release artifact: the registered manifest does not parse", logx.ID("device_id", d.ID), logx.Class("manifest_invalid"))
		httpx.Problem(w, r, api.CodeInternal, 0)
		return
	}
	f, info, err := openArtifact(filepath.Join(s.ReleasesDir, rel.ArtifactRef))
	if err == nil && info.Size() != art.Size {
		f.Close()
		err = errArtifactChanged
	}
	if err != nil {
		// The operator's directory no longer holds the file that was registered: say so (no
		// path), and answer like a missing release so the agent retries later.
		s.Log.Warn("release artifact: the registered MSI is missing or changed in the releases directory",
			logx.ID("device_id", d.ID), logx.Class(artifactClass(err)))
		httpx.Problem(w, r, api.CodeNotFound, 0)
		return
	}
	defer f.Close()
	// See releaseArtifactWriteDeadline. A writer that cannot set deadlines (a test recorder)
	// keeps the server's own.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(releaseArtifactWriteDeadline))
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Cache-Control", "no-store")
	h.Set(api.HeaderETag, `"`+art.SHA256+`"`)
	http.ServeContent(w, r, "", info.ModTime(), f)
}

var (
	errArtifactChanged    = errors.New("release artifact: size differs from the manifest")
	errArtifactNotRegular = errors.New("release artifact: not a regular file")
)

func artifactClass(err error) string {
	switch {
	case errors.Is(err, errArtifactChanged):
		return "size_mismatch"
	case errors.Is(err, errArtifactNotRegular):
		return "not_regular_file"
	case errors.Is(err, os.ErrNotExist):
		return "missing"
	}
	return "unreadable"
}

// openArtifact opens a regular file that is not a symbolic link, the same rule the releases
// scan applied at registration, checked again because the directory may have changed since.
func openArtifact(path string) (*os.File, os.FileInfo, error) {
	li, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, nil, errArtifactNotRegular
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(li, fi) {
		f.Close()
		if err == nil {
			err = errArtifactNotRegular
		}
		return nil, nil, err
	}
	return f, fi, nil
}

// releaseTarget is the version of the device's target release for the policy response
// (PolicyResponse.ReleaseTarget, informational): "" when updates are off, there is none, or it
// cannot be read (logged; the policy pull itself does not fail for it).
func (s *Service) releaseTarget(r *http.Request, deviceID string) string {
	if s.ReleasesDir == "" {
		return ""
	}
	rel, found, err := s.Store.AgentReleaseTarget(r.Context(), deviceID)
	if err != nil {
		s.Log.Warn("policy: release target not read", logx.ID("device_id", deviceID), logx.Class("release"))
		return ""
	}
	if !found {
		return ""
	}
	return rel.Version
}

// updateReport is the update state of a heartbeat. With updates off on this console no device is
// ever offered a release, so an agent that only misses its rollback copy (state.UpdateCopyLost) has
// nothing to say: it would stay a warning in every digest for no reason.
func (s *Service) updateReport(req api.HeartbeatRequest) *api.UpdateStatus {
	if u := req.Update; u != nil && s.ReleasesDir == "" && state.UpdateCopyLost(string(u.State), string(u.Reason), u.TargetVersion, req.AgentVersion) {
		return nil
	}
	return req.Update
}

// recordUpdate stores the heartbeat's update state (ADR 0041 decision 6). A failure is logged at
// error level and never fails the heartbeat: the agent sends its state again with the next one.
func (s *Service) recordUpdate(r *http.Request, deviceID string, u *api.UpdateStatus) {
	if u == nil {
		if err := s.Store.AgentClearUpdateStatus(r.Context(), deviceID); err != nil {
			s.Log.Error("heartbeat: update state not cleared", logx.ID("device_id", deviceID), logx.Err(err))
		}
		return
	}
	rep := store.UpdateReport{TargetVersion: u.TargetVersion, State: string(u.State), Reason: string(u.Reason), Attempt: u.Attempt,
		InstallExitCode: u.InstallExitCode, Since: u.Since}
	out, err := s.Store.AgentRecordUpdateStatus(r.Context(), deviceID, rep)
	switch {
	case err != nil:
		s.Log.Error("heartbeat: update state not stored", logx.ID("device_id", deviceID), logx.Err(err))
	case out.Unregistered:
		s.Log.Info("heartbeat: a rollback of a version that is not a registered release; nothing blocked",
			logx.ID("device_id", deviceID), logx.Str("version", u.TargetVersion))
	case out.Blocked:
		s.Log.Warn("heartbeat: an update rolled back; the release is blocked for the device until a retry",
			logx.ID("device_id", deviceID), logx.Str("version", u.TargetVersion), logx.Class(string(u.Reason)))
	}
}
