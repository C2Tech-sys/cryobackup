package commands

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/api"
)

// update_agent (ADR 0041 decision 4): the result says the check started; an
// agent with self-update off fails it with self_update_off; bad params are
// invalid; any other refusal is the fixed "failed".
func TestUpdateAgentCommand(t *testing.T) {
	e, _, _ := fixture(t)
	var versions []string
	started, why := true, ""
	e.Handlers.UpdateAgent = func(_ context.Context, v string) (bool, string) {
		versions = append(versions, v)
		return started, why
	}
	res := result(t, e, cmd(1, api.CommandUpdateAgent, `{"version":"0.5.0"}`))
	var m map[string]any
	_ = json.Unmarshal(res.Result, &m)
	if res.Status != api.CommandSucceeded || m["check"] != "started" || len(versions) != 1 || versions[0] != "0.5.0" {
		t.Fatalf("started: %+v %s %v", res, res.Result, versions)
	}
	started, why = false, ReasonSelfUpdateOff
	if res := result(t, e, cmd(2, api.CommandUpdateAgent, `{"version":"0.5.0"}`)); res.Status != api.CommandFailed || reason(t, res) != ReasonSelfUpdateOff {
		t.Fatalf("off: %+v %s", res, res.Result)
	}
	why = "some free text"
	if res := result(t, e, cmd(3, api.CommandUpdateAgent, `{"version":"0.5.0"}`)); reason(t, res) != ReasonFailed {
		t.Fatalf("a free-text reason reached the wire: %s", res.Result)
	}
	for i, p := range []string{`{}`, `{"version":""}`, `[1]`} {
		if res := result(t, e, cmd(byte(4+i), api.CommandUpdateAgent, p)); res.Status != api.CommandFailed || reason(t, res) != ReasonInvalid {
			t.Fatalf("params %s: %+v %s", p, res, res.Result)
		}
	}
	if len(versions) != 3 {
		t.Fatalf("handler called %d times, want 3 (invalid params never reach it)", len(versions))
	}
}
