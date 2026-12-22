package api

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

func okUpdate(state UpdateState, reason UpdateReason) UpdateStatus {
	return UpdateStatus{TargetVersion: "0.5.0", State: state, Reason: reason, Since: t0, Attempt: 1}
}

func TestUpdateStatusValidate(t *testing.T) {
	withCode := func(u UpdateStatus, code int) UpdateStatus { u.InstallExitCode = &code; return u }
	edit := func(u UpdateStatus, f func(*UpdateStatus)) UpdateStatus { f(&u); return u }
	cases := []struct {
		name string
		u    UpdateStatus
		path string // "" = valid
	}{
		{"pending", okUpdate(UpdatePending, ""), ""},
		{"downloading", okUpdate(UpdateDownloading, ""), ""},
		{"verifying", okUpdate(UpdateVerifying, ""), ""},
		{"installing", okUpdate(UpdateInstalling, ""), ""},
		{"updated", okUpdate(UpdateUpdated, ""), ""},
		{"waiting busy", okUpdate(UpdateWaiting, UpdateReasonBusy), ""},
		{"waiting window", okUpdate(UpdateWaiting, UpdateReasonWindow), ""},
		{"waiting before_backup", okUpdate(UpdateWaiting, UpdateReasonBeforeBackup), ""},
		{"failed hash", okUpdate(UpdateFailed, UpdateReasonHashMismatch), ""},
		{"failed install with code", withCode(okUpdate(UpdateFailed, UpdateReasonInstallFailed), 1603), ""},
		{"failed install without code", okUpdate(UpdateFailed, UpdateReasonInstallFailed), ""},
		{"rolled back not confirmed", okUpdate(UpdateRolledBack, UpdateReasonNotConfirmed), ""},
		{"rolled back install failed with code", withCode(okUpdate(UpdateRolledBack, UpdateReasonInstallFailed), 1603), ""},

		{"unknown state", okUpdate("exploded", ""), "state"},
		{"empty state", okUpdate("", ""), "state"},
		{"unknown reason", okUpdate(UpdateFailed, "gremlins"), "reason"},
		{"waiting without reason", okUpdate(UpdateWaiting, ""), "reason"},
		{"waiting with a failure reason", okUpdate(UpdateWaiting, UpdateReasonDiskFull), "reason"},
		{"failed without reason", okUpdate(UpdateFailed, ""), "reason"},
		{"failed with a waiting reason", okUpdate(UpdateFailed, UpdateReasonBusy), "reason"},
		{"rolled back without reason", okUpdate(UpdateRolledBack, ""), "reason"},
		{"rolled back with hash mismatch", okUpdate(UpdateRolledBack, UpdateReasonHashMismatch), "reason"},
		{"rolled back with a waiting reason", okUpdate(UpdateRolledBack, UpdateReasonWindow), "reason"},
		{"pending with reason", okUpdate(UpdatePending, UpdateReasonBusy), "reason"},
		{"updated with reason", okUpdate(UpdateUpdated, UpdateReasonInternal), "reason"},
		{"installing with reason", okUpdate(UpdateInstalling, UpdateReasonInstallFailed), "reason"},
		{"exit code without install_failed", withCode(okUpdate(UpdateFailed, UpdateReasonDiskFull), 112), "install_exit_code"},
		{"exit code on installing", withCode(okUpdate(UpdateInstalling, ""), 0), "install_exit_code"},
		{"exit code on not_confirmed", withCode(okUpdate(UpdateRolledBack, UpdateReasonNotConfirmed), 1), "install_exit_code"},
		{"target dev", edit(okUpdate(UpdatePending, ""), func(u *UpdateStatus) { u.TargetVersion = "dev" }), "target_version"},
		{"target describe", edit(okUpdate(UpdatePending, ""), func(u *UpdateStatus) { u.TargetVersion = "v0.3.0-12-gabc" }), "target_version"},
		{"target four parts", edit(okUpdate(UpdatePending, ""), func(u *UpdateStatus) { u.TargetVersion = "0.0.0.217" }), "target_version"},
		{"target empty", edit(okUpdate(UpdatePending, ""), func(u *UpdateStatus) { u.TargetVersion = "" }), "target_version"},
		{"attempt 0", edit(okUpdate(UpdatePending, ""), func(u *UpdateStatus) { u.Attempt = 0 }), "attempt"},
		{"attempt negative", edit(okUpdate(UpdatePending, ""), func(u *UpdateStatus) { u.Attempt = -1 }), "attempt"},
		{"since before 2001", edit(okUpdate(UpdatePending, ""), func(u *UpdateStatus) { u.Since = t0.AddDate(-100, 0, 0) }), "since"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.u.Validate()
			if c.path == "" {
				if err != nil {
					t.Fatalf("valid status refused: %v", err)
				}
				return
			}
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("err = %v, want a ValidationError at %s", err, c.path)
			}
			found := false
			for _, p := range ve.Problems {
				found = found || p.Path == c.path
			}
			if !found {
				t.Errorf("problems %v do not name %s", ve.Problems, c.path)
			}
		})
	}
}

// Every failure reason is accepted with failed, and every waiting reason with
// waiting; Enums lists exactly the two sets.
func TestUpdateVocabularies(t *testing.T) {
	for _, r := range updateFailureReasons {
		if err := okUpdate(UpdateFailed, r).Validate(); err != nil {
			t.Errorf("failed/%s: %v", r, err)
		}
		if err := okUpdate(UpdateWaiting, r).Validate(); err == nil {
			t.Errorf("waiting/%s accepted", r)
		}
	}
	for _, r := range updateWaitingReasons {
		if err := okUpdate(UpdateWaiting, r).Validate(); err != nil {
			t.Errorf("waiting/%s: %v", r, err)
		}
	}
	if got := len(Enums()[EnumUpdateReason]); got != 17 {
		t.Errorf("update_reason has %d values, want 3 waiting + 14 failure", got)
	}
	if got := len(Enums()[EnumUpdateState]); got != 8 {
		t.Errorf("update_state has %d values, want 8", got)
	}
}

func TestHeartbeatCarriesTheUpdateStatus(t *testing.T) {
	r := okHeartbeat()
	if err := r.Validate(); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	r.Update = &UpdateStatus{TargetVersion: "dev", State: UpdateWaiting, Since: t0, Attempt: 1}
	var ve *ValidationError
	if err := r.Validate(); !errors.As(err, &ve) {
		t.Fatalf("err = %v", err)
	}
	paths := map[string]bool{}
	for _, p := range ve.Problems {
		paths[p.Path] = true
	}
	if !paths["update.target_version"] || !paths["update.reason"] {
		t.Errorf("problems %v; want update.target_version and update.reason", ve.Problems)
	}
	r.Update = nil
	if err := r.Validate(); err != nil {
		t.Errorf("a heartbeat without update: %v", err)
	}
}

// The release verification errors map one to one onto three reason codes.
func TestReleaseFailureReason(t *testing.T) {
	_, err := release.Verify(nil, []byte("{}"), "ed25519:0000000000000000:")
	cases := []struct {
		err  error
		want UpdateReason
	}{
		{nil, ""},
		{release.ErrUnknownKey, UpdateReasonUnknownKey},
		{release.ErrSignatureInvalid, UpdateReasonSignatureInvalid},
		{&release.ManifestError{Field: "version", Problem: "x"}, UpdateReasonManifestInvalid},
		{errors.Join(errors.New("context"), release.ErrUnknownKey), UpdateReasonUnknownKey},
		{errors.New("disk on fire"), UpdateReasonInternal},
		{err, UpdateReasonSignatureInvalid}, // a malformed signature string from Verify itself
	}
	for _, c := range cases {
		if got := ReleaseFailureReason(c.err); got != c.want {
			t.Errorf("ReleaseFailureReason(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}

func TestQueryCurrentVersion(t *testing.T) {
	if QueryCurrentVersion != "current" {
		t.Errorf("QueryCurrentVersion = %q; the agent and the console agree on \"current\"", QueryCurrentVersion)
	}
}

// The OpenAPI document lists exactly the update vocabularies of this package.
func TestOpenAPIUpdateStatusEnums(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "api", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	i := strings.Index(doc, "\n    UpdateStatus:\n")
	if i < 0 {
		t.Fatal("api/openapi.yaml has no UpdateStatus schema")
	}
	block := doc[i+1:]
	if j := strings.Index(block, "\n    HeartbeatResponse:"); j >= 0 {
		block = block[:j]
	}
	for field, enum := range map[string]string{"state": EnumUpdateState, "reason": EnumUpdateReason} {
		m := regexp.MustCompile(`(?m)^        ` + field + `: \{type: string, enum: \[([^\]]*)\]\}`).FindStringSubmatch(block)
		if m == nil {
			t.Errorf("UpdateStatus.%s has no enum in api/openapi.yaml", field)
			continue
		}
		var got []string
		for _, v := range strings.Split(m[1], ",") {
			got = append(got, strings.TrimSpace(v))
		}
		if want := Enums()[enum]; !reflect.DeepEqual(got, want) {
			t.Errorf("UpdateStatus.%s in api/openapi.yaml = %v, want %v", field, got, want)
		}
	}
	if !strings.Contains(doc, "        update: {$ref: '#/components/schemas/UpdateStatus'}") {
		t.Error("HeartbeatRequest.update does not refer to UpdateStatus")
	}
}
