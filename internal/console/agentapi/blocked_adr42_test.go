package agentapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/restic"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// ADR 0042, through the real handler: a heartbeat with backups_blocked makes the device FAILED
// although its newest backup succeeded; the next heartbeat without the field clears it. An older
// agent, which never sends the field, is judged as before.
func TestHeartbeatBlockedBackupsRaiseFailedAndClear(t *testing.T) {
	h := newHarness(t)
	e := h.enrolled()
	tok := string(e.DeviceToken)
	ctx := context.Background()
	beat := func(b api.BackupsBlocked) state.DeviceState {
		t.Helper()
		h.clk.Advance(time.Minute)
		hb := hbReq(h)
		hb.DeviceTime, hb.BackupsBlocked = h.clk.Now(), b
		body, err := json.Marshal(hb)
		if err != nil {
			t.Fatal(err)
		}
		if b == "" && strings.Contains(string(body), "backups_blocked") {
			t.Fatalf("an old agent's heartbeat must not carry the field: %s", body)
		}
		if r := h.do("POST", api.RouteHeartbeat, tok, body); r.code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", r.code, r.body)
		}
		f, err := h.st.LoadDeviceFacts(ctx, store.ScopeAll(), e.DeviceID)
		if err != nil || !f.Complete {
			t.Fatalf("facts: %v (%s)", err, f.LoadErrorClass)
		}
		return state.Classify(f, h.clk.Now())
	}

	// An old agent, never backed up yet: inside the grace.
	if got := beat(""); got.Primary != state.StatePendingFirst || got.Reason == state.ReasonAgentBlocked {
		t.Fatalf("old agent after enrollment: %s %s", got.Primary, got.Reason)
	}
	got := beat(api.BlockedRepoKey)
	if got.Primary != state.StateBlank || got.Reason != state.ReasonAgentBlocked || got.Detail.BackupsBlocked != "repo_key" || got.Alarm != state.SeverityCritical {
		t.Fatalf("blocked inside the grace: %s %s %q %s", got.Primary, got.Reason, got.Detail.BackupsBlocked, got.Alarm)
	}

	run := h.run(restic.OutcomeSuccess, 30*time.Second)
	if r := h.do("POST", api.RouteRuns, tok, api.RunsRequest{Runs: []api.RunRecord{run}}); r.code != http.StatusOK {
		t.Fatalf("run: %d %s", r.code, r.body)
	}
	if got = beat(""); got.Primary != state.StateOK || got.Detail.BackupsBlocked != "" {
		t.Fatalf("after a successful run, not blocked: %s %v", got.Primary, got.Flags)
	}
	for _, v := range []api.BackupsBlocked{api.BlockedJournal, api.BlockedStateDir, api.BlockedRestic, api.BlockedRepoKey} {
		if !v.Valid() {
			t.Fatalf("%s is not a wire value", v)
		}
		got = beat(v)
		if got.Primary != state.StateFailed || got.Reason != state.ReasonAgentBlocked || got.Detail.BackupsBlocked != string(v) || got.Alarm != state.SeverityCritical {
			t.Fatalf("%s: %s %s %q %s", v, got.Primary, got.Reason, got.Detail.BackupsBlocked, got.Alarm)
		}
		// The console has words of its own for every value the wire carries.
		if w := state.BackupsBlockedWords(string(v)); w == "" || w == state.BackupsBlockedWords("something_new") {
			t.Fatalf("%s has no words of its own: %q", v, w)
		}
		since := got.Since
		if got = beat(v); !got.Since.Equal(since) || since.IsZero() {
			t.Fatalf("%s: since moved with a heartbeat: %v then %v", v, since, got.Since)
		}
		if got = beat(""); got.Primary != state.StateOK || got.Reason != "" {
			t.Fatalf("%s cleared: %s %s", v, got.Primary, got.Reason)
		}
	}
}
