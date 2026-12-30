package ui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminapi"
	"github.com/c2tech-sys/cryobackup/internal/console/auth"
	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/console/httpx"
	"github.com/c2tech-sys/cryobackup/internal/console/jobs"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/logx"
	"github.com/c2tech-sys/cryobackup/internal/release"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// Agent updates in the pages (ADR 0041 decisions 3 to 6): the Releases page (S20: the releases,
// each one's rollout, Promote to stable, Withdraw, Scan now and the rejected files) and the device
// page's "Agent updates" block on its Settings tab (Pin version, Follow ring, Update now, Retry
// update). Both read the store and the evaluator's health.Releases, the same source the admin API
// and banner C16 read, and every change goes through the store's audited calls, as the API's do.
// Nothing here works only with JavaScript: every action is a form post that redirects back.

// Route patterns of the pages.
const (
	releasesPath        = "/releases"
	patReleases         = "GET /releases"
	patReleasePromote   = "POST /ui/releases/{version}/promote"
	patReleaseWithdraw  = "POST /ui/releases/{version}/withdraw"
	patReleaseScan      = "POST /ui/releases/scan"
	patDeviceUpdatePin  = "POST /ui/devices/{id}/update/pin"
	patDeviceUpdateNow  = "POST /ui/devices/{id}/update/now"
	patDeviceUpdateRetr = "POST /ui/devices/{id}/update/retry"
)

// updatesUIPatterns lists the routes registerUpdates serves (Patterns), so the route-set,
// audit and role tests see them.
func updatesUIPatterns() []string {
	return []string{patReleases, patReleasePromote, patReleaseWithdraw, patReleaseScan, patDeviceUpdatePin, patDeviceUpdateNow, patDeviceUpdateRetr}
}

func (s *Service) registerUpdates(r httpx.Registrar) {
	op := func(h http.HandlerFunc) http.Handler { return s.Auth.Require(auth.RoleOperator, auth.ModeUI, h) }
	ad := func(h http.HandlerFunc) http.Handler { return s.Auth.Require(auth.RoleAdmin, auth.ModeUI, h) }
	ow := func(h http.HandlerFunc) http.Handler { return s.Auth.Require(auth.RoleOwner, auth.ModeUI, h) }
	// Architecture §5.3 (S20): the Releases page is the owner's, like the changes it offers.
	r.Handle(patReleases, ow(s.releasesPage))
	r.Handle(patReleasePromote, ow(s.releaseChangePost(true)))
	r.Handle(patReleaseWithdraw, ow(s.releaseChangePost(false)))
	r.Handle(patReleaseScan, ow(s.releaseScanPost))
	r.Handle(patDeviceUpdatePin, ad(s.devicePinPost))
	r.Handle(patDeviceUpdateNow, op(s.deviceUpdateNowPost))
	r.Handle(patDeviceUpdateRetr, op(s.deviceRetryPost))
}

// releases is the agent-update side the pages read (nil: updates are off).
func (s *Service) releases() *health.Releases {
	if s.Fleet == nil {
		return nil
	}
	return s.Fleet.Releases
}

// ---- vocabulary ----

// updateChip is the chip of an update state: the state's word, upper case. A failure or a
// rollback is a warning (the device still runs a working agent, ADR 0041 decision 6), an update in
// progress is info and pulses, an update done is OK.
func updateChip(id, code string) Chip {
	c := Chip{ID: id, Label: strings.ToUpper(state.UpdateStateWord(code)), Class: ClassNeutral, Small: true}
	switch code {
	case "pending", "waiting":
		c.Class = ClassInfo
	case "downloading", "verifying", "installing":
		c.Class, c.Pulse = ClassInfo, true
	case "updated":
		c.Class = ClassOK
	case state.UpdateStateFailed, state.UpdateStateRolledBack:
		c.Class = ClassWarn
	case state.UpdateStateNotSeen:
		c.Dashed = true
	}
	return c
}

// channelChip is a release's channel, or WITHDRAWN.
func channelChip(r store.AgentRelease) Chip {
	switch {
	case r.Withdrawn():
		return Chip{Label: "WITHDRAWN", Class: ClassNeutral, Small: true, Dashed: true}
	case r.Channel == store.ReleaseChannelStable:
		return Chip{Label: "STABLE", Class: ClassOK, Small: true}
	}
	return Chip{Label: "PILOT", Class: ClassInfo, Small: true}
}

// updatesOffText says how updates are turned on; it names the two configuration keys, never a value.
const updatesOffText = "Agent updates are off on this console. They turn on when its configuration sets releases_dir (the folder the signed releases are copied to) and release_public_keys (the release public keys the console trusts), and the console is restarted."

// The notices the pages' redirects can show (cmd= on the device page, msg= on the Releases page).
var updateNotices = map[string]CauseView{
	"upd_pinned":          {Class: ClassOK, Title: "Version pinned.", Text: "The device is offered only this version until you change the pin or choose Follow ring."},
	"upd_follow":          {Class: ClassOK, Title: "Following its ring.", Text: "The pin is cleared: the device takes the newest release of its ring."},
	"upd_pin_same":        {Class: ClassInfo, Title: "Nothing changed.", Text: "The device already had that setting."},
	"upd_now":             {Class: ClassOK, Title: "Update now queued.", Text: "The agent checks for its release at once, ignores its update window and still waits until no backup is running."},
	"upd_retry":           {Class: ClassOK, Title: "Retry requested.", Text: "The release is offered to the device again and the agent was asked to check now."},
	"err_upd_off":         {Class: ClassWarn, Title: "Not changed.", Text: updatesOffText},
	"err_upd_pin":         {Class: ClassCrit, Title: "Not pinned.", Text: "Pin a registered release that is not withdrawn, or choose Follow ring."},
	"err_upd_no_target":   {Class: ClassWarn, Title: "Nothing to update to.", Text: "No release is offered to this device: none is registered for its ring, every one is withdrawn or rolled back here, its pin is not offered, or the device already runs a newer version."},
	"err_upd_not_blocked": {Class: ClassInfo, Title: "Nothing to retry.", Text: "That release did not roll back on this device. Use Update now to ask it to update."},
	"err_upd_key":         {Class: ClassWarn, Title: "Not retried.", Text: "This form was already used for another action, so nothing was changed. Press Retry update on this page."},
}

var releaseNotices = map[string]CauseView{
	"promoted":       {Class: ClassOK, Title: "Promoted to stable.", Text: "Stable devices take it at their next hourly release check; Update now on a device asks at once."},
	"withdrawn":      {Class: ClassOK, Title: "Withdrawn.", Text: "It is offered to no device. Devices that already run it keep it."},
	"unchanged":      {Class: ClassInfo, Title: "Nothing changed.", Text: "The release already was so."},
	"scan_started":   {Class: ClassOK, Title: "Scan started.", Text: "release-check reads the releases directory now; this page shows what it found once its pass ends. Reload in a moment."},
	"scanned":        {Class: ClassOK, Title: "Scanned.", Text: "The releases directory was read again."},
	"err_off":        {Class: ClassWarn, Title: "Not changed.", Text: updatesOffText},
	"err_withdrawn":  {Class: ClassWarn, Title: "Not promoted.", Text: "A withdrawn release cannot be promoted. Register a new version instead."},
	"err_no_release": {Class: ClassWarn, Title: "No such release.", Text: "That version is not registered."},
	"err_no_scan":    {Class: ClassWarn, Title: "Not scanned.", Text: "This console runs no release-check, so nothing can be scanned now."},
}

// The device page shows its notices through the action bar's cmd= codes (noticeFrom).
func init() {
	for k, v := range updateNotices {
		if _, taken := cmdNotices[k]; taken {
			panic("ui: notice code " + k + " is used twice")
		}
		cmdNotices[k] = v
	}
}

var noticeCodeRE = regexp.MustCompile(`^[a-z_]{1,24}$`)

func noticeOf(table map[string]CauseView, code string) *CauseView {
	if !noticeCodeRE.MatchString(code) {
		return nil
	}
	if n, ok := table[code]; ok {
		return &n
	}
	return nil
}

// ---- the device page's block ----

// AgentUpdatesView is the "Agent updates" block of the device page's Settings tab.
type AgentUpdatesView struct {
	DeviceID string
	CSRF     string
	// Off: agent updates are off on this console (OffText says how to turn them on).
	Off     bool
	OffText string
	Retired bool
	Facts   []Fact
	State   Chip
	// StateText is the reason in words, with the release and the attempt; Since and SinceISO when the
	// agent entered the state, Reported when the console last heard it.
	StateText         string
	Since, SinceISO   string
	Reported          string
	Held              string // why a pinned device is offered nothing ("" when it is not held)
	SelfUpdateOff     bool   // the newest update_agent answered self_update_off
	SelfUpdateOffText string // what to do about it
	RetryRequested    string // a retry is pending for the rolled-back version (store.RetryPending)
	// RolledBackNote: the reported rollback has no block and no pending retry (a version the
	// console never registered is never blocked; a retry's command may have expired or failed).
	RolledBackNote     string
	Retries            []RetryForm
	Pin                PinForm
	NowAction, NowKey  string
	CanNow             bool
	NowWhy             string
	PinWhy, ActionsWhy string // why the controls are read-only for this account
}

// PinForm is the Pin version control: Follow ring or one registered, offered release.
type PinForm struct {
	Action  string
	Options []Option
	CanEdit bool
}

// RetryForm is one Retry update button, for a release that rolled back on the device.
type RetryForm struct {
	Action, Version, Key, Text string
}

// updateBlock builds the block; nil when the device's update picture cannot be read (the tab
// says so instead of showing an empty block).
func (s *Service) updateBlock(ctx context.Context, p *auth.Principal, dev store.Device, c fmtCtx) (*AgentUpdatesView, error) {
	info, err := s.Store.DeviceUpdateStatus(ctx, p.Scope, dev.ID)
	if err != nil {
		return nil, err
	}
	v := &AgentUpdatesView{DeviceID: dev.ID, CSRF: p.CSRF, Off: s.releases() == nil, OffText: updatesOffText, Retired: dev.RetiredAt != nil}
	ring := "Stable"
	if info.Ring == store.ReleaseChannelPilot {
		ring = "Pilot (receives agent updates first)"
	}
	running := "not reported"
	if info.AgentVersion != "" {
		running = safeVersion(info.AgentVersion)
	}
	target := info.Target
	if target == "" {
		target = "none"
	}
	pin := "none: follows its ring"
	if info.Pin != "" {
		pin = info.Pin
	}
	v.Facts = []Fact{{Key: "Running", Value: running, Mono: true}, {Key: "Ring", Value: ring}, {Key: "Pinned version", Value: pin, Mono: info.Pin != ""},
		{Key: "Target", Value: target, Mono: info.Target != ""}}
	v.Held = adminapi.HeldText(info.Held, info.Pin)

	u := info.Status
	v.State = updateChip("upd-state", u.State)
	if u.State == store.UpdateNotSeen {
		v.StateText = "The agent reports no update state: it has had nothing to update, or it is an agent without self-update."
	} else {
		v.StateText = "Release " + u.TargetVersion + ", attempt " + strconv.Itoa(u.Attempt)
		if state.UpdateCopyLost(u.State, u.Reason, u.TargetVersion, info.AgentVersion) {
			v.StateText = "Release " + u.TargetVersion + " " + state.UpdateCopyLostWords
		} else if why := state.UpdateReasonWordsExit(u.Reason, u.InstallExitCode); why != "" {
			v.StateText += ": " + why
		}
		v.StateText += "."
		if u.Since != nil {
			v.Since, v.SinceISO = c.dayClock(*u.Since), u.Since.UTC().Format(time.RFC3339)
		}
		if u.ReportedAt != nil {
			v.Reported = c.dayClock(*u.ReportedAt)
		}
	}
	blocked := map[string]bool{}
	for _, b := range info.Blocks {
		blocked[b.Version] = true
		v.Retries = append(v.Retries, RetryForm{Action: "/ui/devices/" + dev.ID + "/update/retry", Version: b.Version, Key: newUIKey(),
			Text: b.Version + " rolled back on this device (" + state.UpdateReasonWords(b.Reason) + "). It is not offered here again until you press Retry update."})
	}
	// ADR 0041 decision 5: a rolled_back report with no block. The page claims a retry only on
	// positive evidence, a retry of that version recorded since the rollback whose command is still
	// pending (store.RetryPending); otherwise it says what it knows.
	if u.State == state.UpdateStateRolledBack && release.IsRelease(u.TargetVersion) && !blocked[u.TargetVersion] {
		pending, err := s.Store.RetryPending(ctx, p.Scope, dev.ID, u.TargetVersion)
		if err != nil {
			return nil, err
		}
		if pending {
			v.RetryRequested = "Retry requested for " + u.TargetVersion + ", waiting for the agent to report."
		} else {
			v.RolledBackNote = u.TargetVersion + " rolled back on this device and is not blocked here, and no retry is waiting for the agent."
		}
	}
	if off, err := s.selfUpdateOff(ctx, p, dev.ID); err == nil && off {
		v.SelfUpdateOff, v.SelfUpdateOffText = true, upperFirstWord(state.UpdateReasonWords("self_update_off"))+"."
	}

	// Pin version: Follow ring, then every registered release that is not withdrawn, newest first.
	v.Pin = PinForm{Action: "/ui/devices/" + dev.ID + "/update/pin", CanEdit: p.Role >= auth.RoleAdmin && !v.Off && !v.Retired}
	v.Pin.Options = append(v.Pin.Options, Option{Value: "", Label: "Follow ring", Selected: info.Pin == ""})
	rels, err := s.Store.ListReleases(ctx, store.ScopeAll())
	if err != nil {
		return nil, err
	}
	pinListed := info.Pin == ""
	for _, r := range rels {
		if r.Withdrawn() {
			if r.Version == info.Pin { // the pin it holds, shown so the form says what is set
				v.Pin.Options = append(v.Pin.Options, Option{Value: r.Version, Label: r.Version + " (withdrawn)", Selected: true})
				pinListed = true
			}
			continue
		}
		v.Pin.Options = append(v.Pin.Options, Option{Value: r.Version, Label: r.Version + " (" + r.Channel + ")", Selected: r.Version == info.Pin})
		pinListed = pinListed || r.Version == info.Pin
	}
	if v.RolledBackNote != "" {
		registered := false
		for _, r := range rels {
			registered = registered || r.Version == u.TargetVersion
		}
		if !registered {
			v.RolledBackNote = u.TargetVersion + " rolled back on this device. It is not a release this console registered, so it is not blocked here and there is nothing to retry."
		}
	}
	if !pinListed {
		v.Pin.Options = append(v.Pin.Options, Option{Value: info.Pin, Label: info.Pin + " (not registered)", Selected: true})
	}
	switch {
	case v.Off || v.Retired:
	case p.Role < auth.RoleAdmin:
		v.PinWhy = "Pinning a version needs the admin role."
	}

	v.NowAction, v.NowKey = "/ui/devices/"+dev.ID+"/update/now", newUIKey()
	current := info.Target != "" && info.Target == info.AgentVersion
	older := store.OlderRelease(info.Target, info.AgentVersion)
	devBuild := info.AgentVersion != "" && !release.IsRelease(info.AgentVersion) // GET /release answers it with nothing
	v.CanNow = !v.Off && !v.Retired && p.Role >= auth.RoleOperator && info.Target != "" && !current && !older && !devBuild
	if !v.Off && !v.Retired && !v.SelfUpdateOff && store.OlderRelease(info.AgentVersion, info.Target) && (u.State == store.UpdateNotSeen || u.TargetVersion != info.Target) {
		v.StateText += " Release " + info.Target + " is offered to this device, and its agent has not reported on it. An agent that updates itself asks about once an hour"
		if v.CanNow {
			v.StateText += ", or at once with Update now"
		}
		v.StateText += "."
	}
	switch {
	case v.Off || v.Retired:
	case p.Role < auth.RoleOperator:
		v.ActionsWhy = "Update now and Retry update need the operator role."
	case current:
		v.NowWhy = "The device already runs its target, " + info.Target + ": there is nothing to update to."
	case older:
		v.NowWhy = adminapi.OlderTargetText(info.Target, safeVersion(info.AgentVersion))
	case info.Target != "" && devBuild:
		v.NowWhy = "The device runs a development build (" + safeVersion(info.AgentVersion) + "), which never updates itself: install a release with the RMM installer."
	case info.Target == "" && v.Held == "":
		v.NowWhy = "No release is offered to this device's ring yet, so there is nothing to update to."
	case info.Target == "":
		v.NowWhy = "The pin holds this device: there is nothing to update to."
	}
	if p.Role < auth.RoleOperator || v.Off || v.Retired {
		v.Retries = nil
		if len(info.Blocks) > 0 && !v.Off && !v.Retired {
			for _, b := range info.Blocks {
				v.ActionsWhy += " " + b.Version + " rolled back on this device and waits for a retry."
			}
			v.ActionsWhy = strings.TrimSpace(v.ActionsWhy)
		}
	}
	return v, nil
}

// selfUpdateOff reports whether the device's newest update_agent command failed with
// self_update_off: an agent built without a release key, which updates only through an RMM.
func (s *Service) selfUpdateOff(ctx context.Context, p *auth.Principal, deviceID string) (bool, error) {
	page, err := s.Store.ListDeviceCommands(ctx, p.Scope, deviceID, store.CommandFilter{Type: store.CommandUpdateAgent}, s.now(), 0, 0, 0, 1)
	if err != nil || len(page.Items) == 0 {
		return false, err
	}
	c := page.Items[0]
	if c.Status != "failed" || len(c.Result) == 0 {
		return false, nil
	}
	var d resultDoc
	_ = json.Unmarshal(c.Result, &d)
	return d.Reason == "self_update_off", nil
}

// updatePostDevice reads the form and the device of a device update post; ok false when the
// answer was written (a 404 for a device outside scope comes before anything else).
func (s *Service) updatePostDevice(w http.ResponseWriter, r *http.Request) (*auth.Principal, string, bool) {
	p := principal(r)
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		s.errorPage(w, r, p, http.StatusBadRequest, "Form not read", "The form could not be read.")
		return p, "", false
	}
	id := r.PathValue("id")
	if _, err := s.Store.GetDevice(r.Context(), p.Scope, id); err != nil {
		s.storeFailed(w, r, p, err)
		return p, "", false
	}
	if s.releases() == nil {
		back(w, r, id, "settings", "err_upd_off")
		return p, "", false
	}
	return p, id, true
}

func (s *Service) devicePinPost(w http.ResponseWriter, r *http.Request) {
	p, id, ok := s.updatePostDevice(w, r)
	if !ok {
		return
	}
	version := strings.TrimSpace(r.PostFormValue("version"))
	_, changed, err := s.Store.SetDevicePinAudited(r.Context(), p.Scope, id, version, s.actor(r, p))
	switch {
	case err == nil && !changed:
		back(w, r, id, "settings", "upd_pin_same")
	case err == nil:
		s.changed() // the target moved: OUTDATED reads it
		code := "upd_pinned"
		if version == "" {
			code = "upd_follow"
		}
		back(w, r, id, "settings", code)
	case len(store.FieldErrors(err)) > 0:
		back(w, r, id, "settings", "err_upd_pin")
	case errors.Is(err, store.ErrDeviceRetired):
		back(w, r, id, "settings", "err_retired")
	default:
		s.storeFailed(w, r, p, err)
	}
}

func (s *Service) deviceUpdateNowPost(w http.ResponseWriter, r *http.Request) {
	p, id, ok := s.updatePostDevice(w, r)
	if !ok {
		return
	}
	res, err := s.Store.UpdateDeviceNowAudited(r.Context(), p.Scope, id, formKey(r), s.actor(r, p))
	switch {
	case err == nil:
		if res.Created {
			s.wakeAgent(id)
			s.changed()
		}
		code := "upd_now"
		if res.Coalesced {
			code = "coalesced"
		}
		back(w, r, id, "settings", code)
	case errors.Is(err, store.ErrNoReleaseTarget):
		back(w, r, id, "settings", "err_upd_no_target")
	case errors.Is(err, store.ErrDeviceRetired):
		back(w, r, id, "settings", "err_retired")
	case errors.Is(err, store.ErrInvalid):
		back(w, r, id, "settings", "err_invalid")
	default:
		s.storeFailed(w, r, p, err)
	}
}

func (s *Service) deviceRetryPost(w http.ResponseWriter, r *http.Request) {
	p, id, ok := s.updatePostDevice(w, r)
	if !ok {
		return
	}
	version := strings.TrimSpace(r.PostFormValue("version"))
	key := formKey(r)
	// The blocks are read before the key: when the first of two submits commits between the two
	// reads, the second still finds its key. The other way round it would find neither the key nor
	// the block and be told there is nothing to retry.
	info, err := s.Store.DeviceUpdateStatus(r.Context(), p.Scope, id)
	if err != nil {
		s.storeFailed(w, r, p, err)
		return
	}
	// A double submit lands on the first one's answer: a key that already made this retry is
	// answered as done before the block is judged (the first submit cleared it). A new rollback
	// since then stays blocked until a new retry.
	prev, err := s.Store.RetryByKey(r.Context(), p.Scope, id, version, key)
	switch {
	case errors.Is(err, store.ErrConflict):
		back(w, r, id, "settings", "err_upd_key")
		return
	case err != nil:
		s.storeFailed(w, r, p, err)
		return
	case prev != nil:
		back(w, r, id, "settings", "upd_retry")
		return
	}
	blocked := false
	for _, b := range info.Blocks {
		blocked = blocked || (release.IsRelease(version) && b.Version == version)
	}
	if !blocked {
		back(w, r, id, "settings", "err_upd_not_blocked")
		return
	}
	res, err := s.Store.RetryDeviceUpdateAudited(r.Context(), p.Scope, id, version, key, s.actor(r, p))
	switch {
	case err == nil:
		if res.Queue.Created {
			s.wakeAgent(id)
		}
		s.changed() // the block is gone: the device's target may be this release again
		back(w, r, id, "settings", "upd_retry")
	case errors.Is(err, store.ErrDeviceRetired):
		back(w, r, id, "settings", "err_retired")
	case errors.Is(err, store.ErrConflict): // the key was spent since the read above
		back(w, r, id, "settings", "err_upd_key")
	case len(store.FieldErrors(err)) > 0, errors.Is(err, store.ErrInvalid):
		back(w, r, id, "settings", "err_invalid")
	default:
		s.storeFailed(w, r, p, err)
	}
}

// formKey is the form's idempotency key, or a fresh one.
func formKey(r *http.Request) string {
	key := strings.TrimSpace(r.PostFormValue("key"))
	if key == "" || len(key) > 128 {
		return newUIKey()
	}
	return key
}

// ---- the Releases page ----

// ReleasesPage is S20.
type ReleasesPage struct {
	Page
	Notice *CauseView
	// Off is the updates-off panel; the rest of the page is empty then.
	Off *EmptyView
	// Check is release-check's newest run in a line; CheckWarn the warning when it never ran, failed
	// or is stale (the same judgement as banner C16b).
	Check     string
	CheckWarn *CauseView
	Rows      []ReleaseRow
	Empty     *EmptyView
	Rollout   *RolloutView
	Rejected  RejectedView
	// ScanAction posts Scan now; CanScan is false on a console that runs no release-check.
	ScanAction string
	CanScan    bool
	CSRF       string
	States     []string // the update-state columns' labels, in order
}

// ReleaseRow is one release of the table.
type ReleaseRow struct {
	Version, Notes       string
	Channel              Chip
	Released, Registered string
	ReleasedISO          string
	Withdrawn            string // when it was withdrawn ("" when it is not)
	Counts               []StateCount
	Running              int
	Devices              int
	Href                 string
	Open                 bool
	PromoteAction        string // "" when it cannot be promoted (stable, or withdrawn)
	WithdrawAction       string // "" when it is withdrawn already
}

// StateCount is one update state's device count in a release row.
type StateCount struct {
	Code string
	Chip Chip
	N    int
}

// RolloutView is one release's rollout, opened from its row.
type RolloutView struct {
	Version string
	Close   string
	Rows    []RolloutRow
	Empty   *EmptyView
}

// RolloutRow is one device of a rollout.
type RolloutRow struct {
	Host, Href, Friendly string
	Customer             string
	Ring                 string
	Pin                  string
	State                Chip
	Reason               string
	Since, SinceISO      string
	Reported             string
	Notes                []string
}

// RejectedView is the "Rejected files" panel: the newest scan of the releases directory.
type RejectedView struct {
	Scanned    string
	Unreadable bool
	Rows       []RejectedRow
}

// RejectedRow is one rejected file, by name only.
type RejectedRow struct {
	File, FileID, Reason, Detail string
}

// rejectedReasonWords is a rejection's short label; the row's sentence says what to do.
var rejectedReasonWords = map[string]string{
	"signature_missing":            "Signature missing",
	"not_regular_file":             "Not a regular file",
	"unreadable":                   "Cannot be read",
	"unknown_key":                  "Unknown key",
	"signature_invalid":            "Signature does not verify",
	"manifest_invalid":             "Manifest not valid",
	"msi_missing":                  "MSI missing",
	"msi_not_regular":              "MSI not a regular file",
	"size_mismatch":                "MSI size differs",
	"hash_mismatch":                "MSI hash differs",
	health.ReasonRegisteredDiffers: "Version registered with other files",
}

func (s *Service) releasesPage(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	fleet, ok := s.fleetFor(w, r, p, "Releases")
	if !ok {
		return
	}
	ctx := r.Context()
	c := s.fcAt(ctx, fleet.Computed)
	pg := ReleasesPage{Page: s.page(ctx, p, fleet, "Releases", "releases", "/ui/events"), CSRF: p.CSRF,
		Notice: noticeOf(releaseNotices, r.URL.Query().Get("msg"))}
	for _, st := range state.UpdateStates() {
		pg.States = append(pg.States, state.UpdateStateWord(st))
	}
	rel := s.releases()
	if rel == nil {
		pg.Off = &EmptyView{Kind: "partial", Title: "Agent updates are off", Body: updatesOffText}
		s.render(w, r, http.StatusOK, "releases", "base", pg)
		return
	}
	pg.ScanAction, pg.CanScan = "/ui/releases/scan", rel.ScanNow != nil
	rows, jerr := s.Store.ListJobStates(ctx)
	run := rel.LastRun(rows, jerr, c.Now)
	switch {
	case run.Never && run.FailedClass != "":
		pg.CheckWarn = &CauseView{Class: ClassWarn, Title: "Release manifests not checked.", Text: "release-check failed (" + run.FailedClass + ") and has never finished a pass, so a rejected file would go unnoticed."}
	case run.Never:
		pg.CheckWarn = &CauseView{Class: ClassWarn, Title: "Release manifests not checked.", Text: "release-check has not run yet, so nothing in the releases directory has been read. It runs at start and every 15 minutes; Scan now runs it at once."}
	case run.FailedClass != "":
		pg.CheckWarn = &CauseView{Class: ClassWarn, Title: "Release manifests not checked.", Text: "The newest release-check failed (" + run.FailedClass + "), so the releases directory was not read. The list below is from earlier."}
		pg.Check = "Last finished " + c.dayClock(run.At) + " (" + ageLong(c.Now.Sub(run.At)) + ")."
	case run.Stale:
		pg.CheckWarn = &CauseView{Class: ClassWarn, Title: "Release manifests not checked.", Text: "release-check has not run for " + strconv.Itoa(int(c.Now.Sub(run.At)/time.Minute)) + " min (it runs every 15 minutes), so a newly copied or rejected file would go unnoticed."}
		pg.Check = "Last checked " + c.dayClock(run.At) + "."
	default:
		pg.Check = "Last checked " + c.dayClock(run.At) + " (" + ageLong(c.Now.Sub(run.At)) + "). release-check reads the releases directory every 15 minutes."
	}

	list, err := s.Store.ListReleases(ctx, store.ScopeAll())
	if err != nil {
		s.log().Error("ui: releases failed", logx.Err(err))
		s.render(w, r, http.StatusServiceUnavailable, "error", "base", errorData(pg.Page, 503, "Releases unavailable", "The releases could not be read. This is an alarm, not an empty list. Try again shortly."))
		return
	}
	open := r.URL.Query().Get("rollout")
	for _, sum := range list {
		row := ReleaseRow{Version: sum.Version, Notes: sum.Notes, Channel: channelChip(sum.AgentRelease), Released: c.dayClock(sum.ReleasedAt),
			ReleasedISO: sum.ReleasedAt.UTC().Format(time.RFC3339), Registered: c.dayClock(sum.CreatedAt), Running: sum.Running,
			Href: releasesPath + "?rollout=" + url.QueryEscape(sum.Version) + "#rollout", Open: sum.Version == open}
		if sum.WithdrawnAt != nil {
			row.Withdrawn = c.dayClock(*sum.WithdrawnAt)
		} else {
			row.WithdrawAction = "/ui/releases/" + url.PathEscape(sum.Version) + "/withdraw"
			if sum.Channel != store.ReleaseChannelStable {
				row.PromoteAction = "/ui/releases/" + url.PathEscape(sum.Version) + "/promote"
			}
		}
		for _, st := range state.UpdateStates() {
			if n := sum.States[st]; n > 0 {
				row.Counts = append(row.Counts, StateCount{Code: st, Chip: updateChip("", st), N: n})
				row.Devices += n
			}
		}
		pg.Rows = append(pg.Rows, row)
	}
	if len(pg.Rows) == 0 {
		pg.Empty = &EmptyView{Kind: "neutral", Title: "No releases yet",
			Body: "Copy a signed release (the MSI, its .manifest.json and its .manifest.sig, as cryo-release writes them) into the releases directory. release-check registers it on the pilot ring at its next pass, or now with Scan now."}
	}
	if open != "" {
		pg.Rollout = s.rolloutView(ctx, open, fleet, c)
	}
	rep := rel.Report(ctx)
	pg.Rejected = RejectedView{Scanned: c.dayClock(rep.At), Unreadable: rep.Unreadable}
	for _, f := range rep.Rejected {
		label := rejectedReasonWords[f.Reason]
		if label == "" {
			label = f.Reason
		}
		pg.Rejected.Rows = append(pg.Rejected.Rows, RejectedRow{File: f.File, FileID: jobs.ReleaseFileID(f.File), Reason: label, Detail: f.Detail})
	}
	s.render(w, r, http.StatusOK, "releases", "base", pg)
}

// rolloutView is one release's rollout: every device it applies to, by hostname.
func (s *Service) rolloutView(ctx context.Context, version string, fleet health.Fleet, c fmtCtx) *RolloutView {
	v := &RolloutView{Version: version, Close: releasesPath}
	devs, err := s.Store.ReleaseRollout(ctx, store.ScopeAll(), version)
	switch {
	case errors.Is(err, store.ErrNotFound):
		v.Empty = &EmptyView{Kind: "partial", Title: "No such release", Body: "Version " + safeVersion(version) + " is not registered."}
		v.Version = safeVersion(version)
		return v
	case err != nil:
		s.log().Error("ui: rollout failed", logx.Err(err))
		v.Empty = &EmptyView{Kind: "alarm", Title: "Rollout unavailable", Body: "The rollout could not be read. This is an alarm, not an empty list. Try again shortly."}
		return v
	}
	names := map[string]string{}
	for _, cu := range fleet.View.Customers {
		names[cu.ID] = cu.Name
	}
	for _, d := range devs {
		u := d.Status
		row := RolloutRow{Host: d.Hostname, Href: "/devices/" + d.DeviceID + "/settings", Friendly: d.FriendlyName, Customer: names[d.CustomerID],
			Ring: capFirst(d.Ring), Pin: d.Pin, State: updateChip("", u.State), Reason: state.UpdateReasonWordsExit(u.Reason, u.InstallExitCode)}
		if state.UpdateCopyLost(u.State, u.Reason, u.TargetVersion, d.AgentVersion) {
			row.Reason = state.UpdateCopyLostWords
		}
		if row.Customer == "" {
			row.Customer = "Customer " + d.CustomerID
		}
		if u.Since != nil {
			row.Since, row.SinceISO = c.dayClock(*u.Since), u.Since.UTC().Format(time.RFC3339)
		}
		if u.ReportedAt != nil {
			row.Reported = c.dayClock(*u.ReportedAt)
		} else {
			row.Reported = "never"
		}
		if d.Running {
			row.Notes = append(row.Notes, "runs it")
		}
		if d.Target {
			row.Notes = append(row.Notes, "its target")
		}
		if d.Blocked {
			row.Notes = append(row.Notes, "rolled back here: waits for Retry update")
		}
		v.Rows = append(v.Rows, row)
	}
	if len(v.Rows) == 0 {
		v.Empty = &EmptyView{Kind: "neutral", Title: "No device yet", Body: "No device runs this release, has it as its target or has reported about it. A pilot release reaches the pilot ring; Promote to stable offers it to every stable device."}
	}
	return v
}

func (s *Service) releaseChangePost(promote bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := principal(r)
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		if err := r.ParseForm(); err != nil {
			s.errorPage(w, r, p, http.StatusBadRequest, "Form not read", "The form could not be read.")
			return
		}
		version := r.PathValue("version")
		to := func(code string) {
			v := url.Values{"msg": {code}}
			if release.IsRelease(version) {
				v.Set("rollout", version)
			}
			http.Redirect(w, r, releasesPath+"?"+v.Encode(), http.StatusSeeOther)
		}
		if s.releases() == nil {
			to("err_off")
			return
		}
		var (
			changed bool
			err     error
		)
		if promote {
			_, changed, err = s.Store.PromoteRelease(r.Context(), p.Scope, version, s.actor(r, p))
		} else {
			_, changed, err = s.Store.WithdrawRelease(r.Context(), p.Scope, version, s.actor(r, p))
		}
		switch {
		case errors.Is(err, store.ErrNotFound):
			to("err_no_release")
		case err != nil && promote && errors.Is(err, store.ErrConflict):
			to("err_withdrawn")
		case err != nil:
			s.storeFailed(w, r, p, err)
		case !changed:
			to("unchanged")
		default:
			s.changed() // targets moved: OUTDATED reads them
			if promote {
				to("promoted")
			} else {
				to("withdrawn")
			}
		}
	}
}

func (s *Service) releaseScanPost(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		s.errorPage(w, r, p, http.StatusBadRequest, "Form not read", "The form could not be read.")
		return
	}
	rel := s.releases()
	code := "scan_started"
	switch {
	case rel == nil:
		code = "err_off"
	case rel.ScanNow == nil:
		code = "err_no_scan"
	default:
		rel.ScanNow()
		if s.Fixtures {
			code = "scanned" // fixtures mode reads its fictional directory at once
		}
	}
	http.Redirect(w, r, releasesPath+"?msg="+code, http.StatusSeeOther)
}
