package adminapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/console/auth"
	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/console/httpx"
	"github.com/c2tech-sys/cryobackup/internal/console/jobs"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/release"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// Agent updates (ADR 0041 decisions 3, 4, 5 and 6; architecture §5.2 "Releases and agent updates",
// flow F12). The releases are fleet-wide: listing them and their rollouts needs admin, changing
// them owner, and both an all-customer scope (owners and admins always have one; a scoped account
// is answered 403 like every other scope refusal). A device's own update state is read with
// read_only and its scope, pinned by an admin, updated and retried by an operator.
//
// Routes the store's shape made simpler than architecture §5.2 lists them:
//   - a release is named by its version, not a row id: the version is unique, is what an operator
//     types, and is what every other screen shows;
//   - "Scan now" is POST /releases/scan: it runs release-check at once, the job registers what it
//     verifies (audited as release.register), so there is no request body naming a file;
//   - the per-ring campaign (POST /releases/{id}/rollout) is not here: ADR 0041 leaves campaign
//     filters in M11; rings, pins, Update now and Retry are what this ticket offers.
//
// With agent updates off (no releases_dir: Evaluator.Releases nil) the read routes answer with
// updates_enabled false, never a quiet empty list, and the changes answer 409 updates_off.

// Route patterns (exported for the route-coverage tests and the UI).
const (
	PatternReleases                = "GET /api/v1/releases"
	PatternReleaseRejected         = "GET /api/v1/releases/rejected"
	PatternReleaseScan             = "POST /api/v1/releases/scan"
	PatternReleaseRollout          = "GET /api/v1/releases/{version}/rollout"
	PatternReleasePatch            = "PATCH /api/v1/releases/{version}"
	PatternDeviceUpdate            = "GET /api/v1/devices/{id}/update"
	PatternDeviceUpdatePin         = "PUT /api/v1/devices/{id}/update/pin"
	PatternDeviceUpdateNow         = "POST /api/v1/devices/{id}/update/now"
	PatternDeviceUpdateRetry       = "POST /api/v1/devices/{id}/update/retry"
	releaseBodyMax           int64 = 4 << 10
)

func releasePatterns() []string {
	return []string{PatternReleases, PatternReleaseRejected, PatternReleaseScan, PatternReleaseRollout, PatternReleasePatch,
		PatternDeviceUpdate, PatternDeviceUpdatePin, PatternDeviceUpdateNow, PatternDeviceUpdateRetry}
}

func (s *Service) registerReleases(r httpx.Registrar) {
	req := func(role auth.Role, h http.HandlerFunc) http.Handler { return s.Auth.Require(role, auth.ModeAPI, h) }
	r.Handle(PatternReleases, req(auth.RoleAdmin, s.listReleases))
	r.Handle(PatternReleaseRejected, req(auth.RoleAdmin, s.rejectedReleases))
	r.Handle(PatternReleaseScan, req(auth.RoleOwner, s.scanReleases))
	r.Handle(PatternReleaseRollout, req(auth.RoleAdmin, s.releaseRollout))
	r.Handle(PatternReleasePatch, req(auth.RoleOwner, s.patchRelease))
	r.Handle(PatternDeviceUpdate, req(auth.RoleReadOnly, s.deviceUpdate))
	r.Handle(PatternDeviceUpdatePin, req(auth.RoleAdmin, s.pinDevice))
	r.Handle(PatternDeviceUpdateNow, req(auth.RoleOperator, s.updateDeviceNow))
	r.Handle(PatternDeviceUpdateRetry, req(auth.RoleOperator, s.retryDeviceUpdate))
}

// releases is the agent-update side the routes read: the evaluator's, so the routes, the pages
// and C16 see one releases directory and one release-check. Nil: agent updates are off.
func (s *Service) releases() *health.Releases {
	if s.Fleet == nil {
		return nil
	}
	return s.Fleet.Releases
}

// UpdatesOffConfig names the configuration keys that turn agent updates on (ADR 0041). The
// answer names the keys only, never a value or a host path.
const UpdatesOffConfig = "releases_dir and release_public_keys"

// ---- shapes ----

// ReleaseCheckJSON is release-check's newest run.
type ReleaseCheckJSON struct {
	NeverRan    bool       `json:"never_ran"`
	LastRunAt   *time.Time `json:"last_run_at,omitempty"`
	Stale       bool       `json:"stale"`
	FailedClass string     `json:"failed_class,omitempty"`
}

// ReleaseJSON is one registered release. States counts the devices of its rollout by update
// state (every state of state.UpdateStates, zeros included), without those that only run it;
// Running counts every device that runs it.
type ReleaseJSON struct {
	Version         string         `json:"version"`
	Channel         string         `json:"channel"`
	Withdrawn       bool           `json:"withdrawn"`
	WithdrawnAt     *time.Time     `json:"withdrawn_at,omitempty"`
	ReleasedAt      time.Time      `json:"released_at"`
	RegisteredAt    time.Time      `json:"registered_at"`
	PromotedAt      *time.Time     `json:"promoted_at,omitempty"`
	Artifact        string         `json:"artifact"`
	SHA256          string         `json:"sha256"`
	ResticVersion   string         `json:"restic_version"`
	MinWindowsBuild string         `json:"min_windows_build"`
	Notes           string         `json:"notes,omitempty"`
	Running         int            `json:"running"`
	States          map[string]int `json:"states"`
}

// ReleasesResponse is GET /api/v1/releases.
type ReleasesResponse struct {
	ComputedAt     time.Time `json:"computed_at"`
	UpdatesEnabled bool      `json:"updates_enabled"`
	// Enable names the configuration keys that turn updates on, while they are off.
	Enable        string            `json:"enable,omitempty"`
	ReleaseCheck  *ReleaseCheckJSON `json:"release_check,omitempty"`
	RejectedFiles int               `json:"rejected_files"`
	Releases      []ReleaseJSON     `json:"releases"`
}

// RolloutDeviceJSON is one device of a release's rollout. State is "not_seen" (NotSeen true) when
// the device never reported an update state about this release.
type RolloutDeviceJSON struct {
	DeviceID        string     `json:"device_id"`
	CustomerID      string     `json:"customer_id"`
	Hostname        string     `json:"hostname"`
	FriendlyName    string     `json:"friendly_name,omitempty"`
	Ring            string     `json:"ring"`
	Pin             string     `json:"pin,omitempty"`
	AgentVersion    string     `json:"agent_version"`
	Target          bool       `json:"target"`
	Running         bool       `json:"running"`
	Blocked         bool       `json:"blocked"`
	State           string     `json:"state"`
	StateText       string     `json:"state_text"`
	Reason          string     `json:"reason,omitempty"`
	ReasonText      string     `json:"reason_text,omitempty"`
	Attempt         int        `json:"attempt,omitempty"`
	InstallExitCode *int       `json:"install_exit_code,omitempty"`
	Since           *time.Time `json:"since,omitempty"`
	LastReportedAt  *time.Time `json:"last_reported_at,omitempty"`
	NotSeen         bool       `json:"not_seen"`
}

// RolloutResponse is GET /api/v1/releases/{version}/rollout.
type RolloutResponse struct {
	ComputedAt     time.Time           `json:"computed_at"`
	UpdatesEnabled bool                `json:"updates_enabled"`
	Release        ReleaseJSON         `json:"release"`
	Devices        []RolloutDeviceJSON `json:"devices"`
}

// RejectedFileJSON is one file of the releases directory that was not accepted. File is the
// manifest's name only, never a path; FileID is the id release-check's log lines carry for it
// (jobs.ReleaseFileID), so the operator can find the WARN the file caused.
type RejectedFileJSON struct {
	File   string `json:"file"`
	FileID string `json:"file_id"`
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

// RejectedResponse is GET /api/v1/releases/rejected: the newest scan of the releases directory.
type RejectedResponse struct {
	ComputedAt     time.Time          `json:"computed_at"`
	UpdatesEnabled bool               `json:"updates_enabled"`
	Enable         string             `json:"enable,omitempty"`
	ScannedAt      *time.Time         `json:"scanned_at,omitempty"`
	Unreadable     bool               `json:"unreadable"`
	Files          int                `json:"files"`
	Rejected       []RejectedFileJSON `json:"rejected"`
}

// ScanResponse answers POST /api/v1/releases/scan: release-check was asked to run now.
type ScanResponse struct {
	ComputedAt time.Time `json:"computed_at"`
	Started    bool      `json:"started"`
}

// ReleasePatchRequest is the body of PATCH /api/v1/releases/{version}: exactly one of channel
// "stable" (promote) and withdrawn true (withdraw).
type ReleasePatchRequest struct {
	Channel   *string `json:"channel"`
	Withdrawn *bool   `json:"withdrawn"`
}

// ReleasePatchResponse is the release after the change; Changed is false when it already was so.
type ReleasePatchResponse struct {
	ComputedAt time.Time `json:"computed_at"`
	Changed    bool      `json:"changed"`
	ReleaseJSON
}

// UpdateBlockJSON is a release that rolled back on the device and waits for a retry.
type UpdateBlockJSON struct {
	Version    string    `json:"version"`
	Reason     string    `json:"reason"`
	ReasonText string    `json:"reason_text"`
	BlockedAt  time.Time `json:"blocked_at"`
}

// DeviceUpdateResponse is GET /api/v1/devices/{id}/update.
type DeviceUpdateResponse struct {
	ComputedAt      time.Time         `json:"computed_at"`
	UpdatesEnabled  bool              `json:"updates_enabled"`
	DeviceID        string            `json:"device_id"`
	Ring            string            `json:"ring"`
	Pin             string            `json:"pin,omitempty"`
	AgentVersion    string            `json:"agent_version"`
	Target          string            `json:"target,omitempty"`
	Held            string            `json:"held,omitempty"`
	HeldText        string            `json:"held_text,omitempty"`
	TargetVersion   string            `json:"target_version,omitempty"`
	State           string            `json:"state"`
	StateText       string            `json:"state_text"`
	Reason          string            `json:"reason,omitempty"`
	ReasonText      string            `json:"reason_text,omitempty"`
	Attempt         int               `json:"attempt,omitempty"`
	InstallExitCode *int              `json:"install_exit_code,omitempty"`
	Since           *time.Time        `json:"since,omitempty"`
	LastReportedAt  *time.Time        `json:"last_reported_at,omitempty"`
	Blocked         []UpdateBlockJSON `json:"blocked"`
}

// PinRequest is the body of PUT /api/v1/devices/{id}/update/pin; an empty version clears the pin
// (the device follows its ring again).
type PinRequest struct {
	Version string `json:"version"`
}

// PinResponse is the device's pin after the change.
type PinResponse struct {
	ComputedAt time.Time `json:"computed_at"`
	DeviceID   string    `json:"device_id"`
	Pin        string    `json:"pin,omitempty"`
	Changed    bool      `json:"changed"`
}

// UpdateNowRequest is the optional body of POST /api/v1/devices/{id}/update/now; the key may
// instead come in the Idempotency-Key header.
type UpdateNowRequest struct {
	IdempotencyKey string `json:"idempotency_key"`
}

// RetryRequest is the optional body of POST /api/v1/devices/{id}/update/retry. Version names the
// blocked release to retry; it may be left out when exactly one is blocked.
type RetryRequest struct {
	Version        string `json:"version"`
	IdempotencyKey string `json:"idempotency_key"`
}

// RetryResponse is the retry: the block cleared and the update_agent command queued.
type RetryResponse struct {
	CommandResponse
	Version   string `json:"version"`
	Unblocked bool   `json:"unblocked"`
}

// updateProblem is a 409 with a stable machine reason and a fixed sentence that says why.
type updateProblem struct {
	*api.Error
	Reason string `json:"reason"`
	Detail string `json:"detail"`
}

func writeUpdateProblem(w http.ResponseWriter, r *http.Request, reason, detail string) {
	e := api.NewError(api.CodeConflict)
	e.RequestID = httpx.RequestID(r.Context())
	h := w.Header()
	h.Set("Content-Type", api.ContentTypeProblem)
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(e.Status)
	_ = json.NewEncoder(w).Encode(updateProblem{Error: e, Reason: reason, Detail: detail})
}

func updatesOff(w http.ResponseWriter, r *http.Request) {
	writeUpdateProblem(w, r, "updates_off", "Agent updates are off on this console: set "+UpdatesOffConfig+" in its configuration and restart it.")
}

// OlderTargetText says why a device whose target is older than the version it runs is not updated.
func OlderTargetText(target, running string) string {
	return "The device runs " + running + ", newer than its target " + target + ". Agents never go back to an older version, so there is nothing to update to."
}

// HeldText says why a pinned device is offered nothing (store.DeviceUpdateInfo.Held).
func HeldText(held, pin string) string {
	switch held {
	case store.HeldPinUnregistered:
		return "Pinned to " + pin + ", which is not a registered release: the device is offered nothing until you pin a registered release or follow the ring."
	case store.HeldPinWithdrawn:
		return "Pinned to " + pin + ", which was withdrawn: the device is offered nothing until you pin another release or follow the ring."
	case store.HeldPinBlocked:
		return "Pinned to " + pin + ", which rolled back on this device: it is offered nothing until you press Retry update or change the pin."
	case "":
		return ""
	}
	return "Pinned to " + pin + ": not offered (" + held + ")."
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func releaseJSON(r store.AgentRelease) ReleaseJSON {
	return ReleaseJSON{Version: r.Version, Channel: r.Channel, Withdrawn: r.Withdrawn(), WithdrawnAt: utcPtr(r.WithdrawnAt),
		ReleasedAt: r.ReleasedAt.UTC(), RegisteredAt: r.CreatedAt.UTC(), PromotedAt: utcPtr(r.PromotedAt), Artifact: r.ArtifactRef,
		SHA256: r.SHA256, ResticVersion: r.ResticVersion, MinWindowsBuild: r.MinOS, Notes: r.Notes, States: stateCounts(nil)}
}

// stateCounts is every update state with its count (zero when absent), so a client never has to
// tell a missing key from a zero.
func stateCounts(m map[string]int) map[string]int {
	out := make(map[string]int, len(state.UpdateStates()))
	for _, st := range state.UpdateStates() {
		out[st] = m[st]
	}
	for k, n := range m { // a state added later is counted, not dropped
		out[k] = n
	}
	return out
}

// updateReasonText words why an update waits, failed or rolled back, for a device that runs running.
func updateReasonText(u store.UpdateStatus, running string) string {
	if state.UpdateCopyLost(u.State, u.Reason, u.TargetVersion, running) {
		return state.UpdateCopyLostWords
	}
	return state.UpdateReasonWordsExit(u.Reason, u.InstallExitCode)
}

func rolloutJSON(d store.RolloutDevice) RolloutDeviceJSON {
	u := d.Status
	return RolloutDeviceJSON{DeviceID: d.DeviceID, CustomerID: d.CustomerID, Hostname: d.Hostname, FriendlyName: d.FriendlyName,
		Ring: d.Ring, Pin: d.Pin, AgentVersion: d.AgentVersion, Target: d.Target, Running: d.Running, Blocked: d.Blocked,
		State: u.State, StateText: state.UpdateStateWord(u.State), Reason: u.Reason, ReasonText: updateReasonText(u, d.AgentVersion),
		Attempt: u.Attempt, InstallExitCode: u.InstallExitCode, Since: utcPtr(u.Since), LastReportedAt: utcPtr(u.ReportedAt),
		NotSeen: u.State == store.UpdateNotSeen}
}

func (s *Service) releaseCheckJSON(r *http.Request, rel *health.Releases) *ReleaseCheckJSON {
	rows, err := s.Store.ListJobStates(r.Context())
	run := rel.LastRun(rows, err, s.now())
	return &ReleaseCheckJSON{NeverRan: run.Never, LastRunAt: timePtr(run.At), Stale: run.Stale || run.Never, FailedClass: run.FailedClass}
}

// allScope refuses a caller without an all-customer scope: releases reach every customer.
func (s *Service) allScope(w http.ResponseWriter, r *http.Request, p *auth.Principal) bool {
	if !p.Scope.All {
		s.fail(w, r, store.ErrScope)
		return false
	}
	return true
}

// ---- handlers: releases ----

func (s *Service) listReleases(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	if !s.allScope(w, r, p) {
		return
	}
	rel := s.releases()
	resp := ReleasesResponse{ComputedAt: s.now(), UpdatesEnabled: rel != nil, Releases: []ReleaseJSON{}}
	if rel == nil {
		resp.Enable = UpdatesOffConfig
	} else {
		resp.ReleaseCheck = s.releaseCheckJSON(r, rel)
		resp.RejectedFiles = len(rel.Report(r.Context()).Rejected)
	}
	list, err := s.Store.ListReleases(r.Context(), p.Scope)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for _, sum := range list {
		j := releaseJSON(sum.AgentRelease)
		j.Running, j.States = sum.Running, stateCounts(sum.States)
		resp.Releases = append(resp.Releases, j)
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (s *Service) releaseRollout(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	if !s.allScope(w, r, p) {
		return
	}
	version := r.PathValue("version")
	rel, err := s.Store.GetRelease(r.Context(), version)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	devs, err := s.Store.ReleaseRollout(r.Context(), p.Scope, version)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	resp := RolloutResponse{ComputedAt: s.now(), UpdatesEnabled: s.releases() != nil, Release: releaseJSON(rel), Devices: make([]RolloutDeviceJSON, 0, len(devs))}
	counts := map[string]int{}
	for _, d := range devs {
		resp.Devices = append(resp.Devices, rolloutJSON(d))
		if d.CountsByState() {
			counts[d.Status.State]++
		}
		if d.Running {
			resp.Release.Running++
		}
	}
	resp.Release.States = stateCounts(counts)
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (s *Service) rejectedReleases(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	if !s.allScope(w, r, p) {
		return
	}
	resp := RejectedResponse{ComputedAt: s.now(), Rejected: []RejectedFileJSON{}}
	rel := s.releases()
	if rel == nil {
		resp.Enable = UpdatesOffConfig
		httpx.WriteJSON(w, http.StatusOK, resp)
		return
	}
	rep := rel.Report(r.Context())
	resp.UpdatesEnabled, resp.ScannedAt, resp.Unreadable, resp.Files = true, timePtr(rep.At), rep.Unreadable, rep.Files
	for _, f := range rep.Rejected {
		resp.Rejected = append(resp.Rejected, RejectedFileJSON{File: f.File, FileID: jobs.ReleaseFileID(f.File), Reason: f.Reason, Detail: f.Detail})
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

// scanReleases signals release-check and answers at once; the job's pass (and the scan the
// Releases page reads, health.Releases.Refresh) follows within moments.
func (s *Service) scanReleases(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	if !s.allScope(w, r, p) {
		return
	}
	rel := s.releases()
	if rel == nil {
		updatesOff(w, r)
		return
	}
	if rel.ScanNow == nil {
		writeUpdateProblem(w, r, "scan_unavailable", "This console does not run release-check, so nothing can be scanned now.")
		return
	}
	rel.ScanNow()
	httpx.WriteJSON(w, http.StatusAccepted, ScanResponse{ComputedAt: s.now(), Started: true})
}

func (s *Service) patchRelease(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	if !s.allScope(w, r, p) {
		return
	}
	var req ReleasePatchRequest
	if !decodeBodyMax(w, r, releaseBodyMax, &req) {
		return
	}
	if s.releases() == nil {
		updatesOff(w, r)
		return
	}
	version := r.PathValue("version")
	var (
		rel     store.AgentRelease
		changed bool
		err     error
	)
	switch {
	case req.Channel != nil && req.Withdrawn == nil && *req.Channel == store.ReleaseChannelStable:
		rel, changed, err = s.Store.PromoteRelease(r.Context(), p.Scope, version, actorOf(r, p))
	case req.Withdrawn != nil && req.Channel == nil && *req.Withdrawn:
		rel, changed, err = s.Store.WithdrawRelease(r.Context(), p.Scope, version, actorOf(r, p))
	default:
		// A release is never moved back to pilot or un-withdrawn: register a new version instead.
		s.failM2(w, r, &store.ValidationError{Fields: []store.FieldError{{Field: "channel",
			Message: `Send {"channel":"stable"} to promote or {"withdrawn":true} to withdraw, one at a time.`}}})
		return
	}
	if err != nil {
		if errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotFound) {
			writeUpdateProblem(w, r, "withdrawn", "A withdrawn release cannot be promoted; register a new version instead.")
			return
		}
		s.failM2(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, ReleasePatchResponse{ComputedAt: s.now(), Changed: changed, ReleaseJSON: releaseJSON(rel)})
}

// ---- handlers: one device ----

func (s *Service) deviceUpdate(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	info, err := s.Store.DeviceUpdateStatus(r.Context(), p.Scope, r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	u := info.Status
	resp := DeviceUpdateResponse{ComputedAt: s.now(), UpdatesEnabled: s.releases() != nil, DeviceID: info.DeviceID, Ring: info.Ring, Pin: info.Pin,
		AgentVersion: info.AgentVersion, Target: info.Target, Held: info.Held, HeldText: HeldText(info.Held, info.Pin), TargetVersion: u.TargetVersion,
		State: u.State, StateText: state.UpdateStateWord(u.State), Reason: u.Reason, ReasonText: updateReasonText(u, info.AgentVersion),
		Attempt: u.Attempt, InstallExitCode: u.InstallExitCode, Since: utcPtr(u.Since), LastReportedAt: utcPtr(u.ReportedAt), Blocked: []UpdateBlockJSON{}}
	for _, b := range info.Blocks {
		resp.Blocked = append(resp.Blocked, UpdateBlockJSON{Version: b.Version, Reason: b.Reason, ReasonText: state.UpdateReasonWords(b.Reason), BlockedAt: b.BlockedAt.UTC()})
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (s *Service) pinDevice(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	var req PinRequest
	if !decodeBodyMax(w, r, releaseBodyMax, &req) {
		return
	}
	if s.releases() == nil {
		updatesOff(w, r)
		return
	}
	d, changed, err := s.Store.SetDevicePinAudited(r.Context(), p.Scope, r.PathValue("id"), strings.TrimSpace(req.Version), actorOf(r, p))
	if fe := store.FieldErrors(err); len(fe) > 0 {
		// The store names the column (target_version); the request's field is "version".
		named := make([]store.FieldError, len(fe))
		for i, f := range fe {
			if f.Field == "target_version" {
				f.Field = "version"
			}
			named[i] = f
		}
		s.failM2(w, r, &store.ValidationError{Fields: named})
		return
	}
	if err != nil {
		s.failCommand(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, PinResponse{ComputedAt: s.now(), DeviceID: d.ID, Pin: d.TargetVersion, Changed: changed})
}

// idempotencyKey reads the key from the Idempotency-Key header or the body's field; both, and
// different, is a 400 like POST /commands answers it. ok is false when the answer was written.
func (s *Service) idempotencyKey(w http.ResponseWriter, r *http.Request, body string) (string, bool) {
	key := strings.TrimSpace(body)
	if h := strings.TrimSpace(r.Header.Get("Idempotency-Key")); h != "" {
		if key != "" && key != h {
			s.failM2(w, r, &store.ValidationError{Fields: []store.FieldError{{Field: "idempotency_key", Message: "The header and the body name different keys."}}})
			return "", false
		}
		key = h
	}
	return key, true
}

// decodeOptional decodes a JSON body when there is one: Update now and Retry may be posted
// with none (an empty body, chunked or not, decodes to the zero value).
func decodeOptional(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, releaseBodyMax))
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		httpx.Problem(w, r, api.CodePayloadTooLarge, 0)
		return false
	case err != nil:
		httpx.Problem(w, r, api.CodeInvalidRequest, 0)
		return false
	case len(bytes.TrimSpace(raw)) == 0:
		return true
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	return decodeBodyMax(w, r, releaseBodyMax, v)
}

// writeQueued answers a queued (201), replayed or coalesced (200) update_agent command and wakes
// the device's long poll when it is new.
func (s *Service) writeQueued(w http.ResponseWriter, deviceID string, res store.QueueResult, extra func(CommandResponse) any) {
	if res.Created {
		s.wake(deviceID)
		w.Header().Set("Location", "/api/v1/devices/"+deviceID+"/commands")
	}
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	now := s.now()
	cr := CommandResponse{ComputedAt: now, CommandJSON: commandJSON(res.Command, now), Coalesced: res.Coalesced}
	httpx.WriteJSON(w, status, extra(cr))
}

func (s *Service) updateDeviceNow(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	var req UpdateNowRequest
	if !decodeOptional(w, r, &req) {
		return
	}
	key, ok := s.idempotencyKey(w, r, req.IdempotencyKey)
	if !ok {
		return
	}
	if s.releases() == nil {
		updatesOff(w, r)
		return
	}
	id := r.PathValue("id")
	res, err := s.Store.UpdateDeviceNowAudited(r.Context(), p.Scope, id, key, actorOf(r, p))
	if errors.Is(err, store.ErrNoReleaseTarget) {
		writeUpdateProblem(w, r, "no_release_target", s.noTargetWhy(r, p, id))
		return
	}
	if err != nil {
		s.failCommand(w, r, err)
		return
	}
	s.writeQueued(w, id, res, func(c CommandResponse) any { return c })
}

// noTargetWhy says why a device has nothing to update to: its pin's hold when it has one, else
// the ring's lack of a release.
func (s *Service) noTargetWhy(r *http.Request, p *auth.Principal, id string) string {
	info, err := s.Store.DeviceUpdateStatus(r.Context(), p.Scope, id)
	if err == nil && info.Held != "" {
		return HeldText(info.Held, info.Pin)
	}
	if err == nil && store.OlderRelease(info.Target, info.AgentVersion) {
		return OlderTargetText(info.Target, info.AgentVersion)
	}
	ring := "its ring"
	if err == nil && info.Ring != "" {
		ring = "the " + info.Ring + " ring"
	}
	return "Nothing to update to: no release is offered to " + ring + " (none registered, or every one withdrawn or rolled back on this device)."
}

func (s *Service) retryDeviceUpdate(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	var req RetryRequest
	if !decodeOptional(w, r, &req) {
		return
	}
	key, ok := s.idempotencyKey(w, r, req.IdempotencyKey)
	if !ok {
		return
	}
	if s.releases() == nil {
		updatesOff(w, r)
		return
	}
	id := r.PathValue("id")
	info, err := s.Store.DeviceUpdateStatus(r.Context(), p.Scope, id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	version := strings.TrimSpace(req.Version)
	if version != "" && !release.IsRelease(version) { // never echo a value that is not a version
		s.failM2(w, r, &store.ValidationError{Fields: []store.FieldError{{Field: "version", Message: "Use a release version X.Y.Z."}}})
		return
	}
	// A repeat of an earlier retry's key is answered with that retry's command (200) before the
	// block is judged: the first request cleared it, so judging again would call a queued retry
	// "not blocked" to a client whose first answer was lost. A new rollback since then stays blocked
	// until a new retry. A key that belongs to anything else is refused (409).
	prev, err := s.Store.RetryByKey(r.Context(), p.Scope, id, version, key)
	if err != nil {
		s.failCommand(w, r, err)
		return
	}
	if prev != nil {
		s.writeQueued(w, id, store.QueueResult{Command: *prev}, func(c CommandResponse) any {
			return RetryResponse{CommandResponse: c, Version: commandVersion(prev), Unblocked: false}
		})
		return
	}
	blocked := false
	for _, b := range info.Blocks {
		blocked = blocked || b.Version == version
	}
	switch {
	case version == "" && len(info.Blocks) == 1:
		version, blocked = info.Blocks[0].Version, true
	case version == "" && len(info.Blocks) > 1:
		s.failM2(w, r, &store.ValidationError{Fields: []store.FieldError{{Field: "version", Message: "More than one release rolled back on this device: name the version to retry."}}})
		return
	}
	if !blocked {
		writeUpdateProblem(w, r, "not_blocked", notBlockedWhy(version))
		return
	}
	s.retryInStore(w, r, p, id, version, key)
}

// retryInStore clears the block and queues the command in one store transaction; when another
// retry cleared the block since the caller's read, this one finds that retry's command in flight
// and answers with it.
func (s *Service) retryInStore(w http.ResponseWriter, r *http.Request, p *auth.Principal, id, version, key string) {
	res, err := s.Store.RetryDeviceUpdateAudited(r.Context(), p.Scope, id, version, key, actorOf(r, p))
	if err != nil {
		s.failCommand(w, r, err)
		return
	}
	s.writeQueued(w, id, res.Queue, func(c CommandResponse) any {
		return RetryResponse{CommandResponse: c, Version: version, Unblocked: res.Unblocked}
	})
}

// commandVersion is the version an update_agent command names.
func commandVersion(c *store.Command) string {
	var params struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(c.Params, &params)
	return params.Version
}

// notBlockedWhy is the 409 of a retry with nothing to retry.
func notBlockedWhy(version string) string {
	if version == "" {
		return "Nothing to retry: no release rolled back on this device. Use Update now to ask it to update."
	}
	return "Nothing to retry: release " + version + " did not roll back on this device. Use Update now to ask it to update."
}
