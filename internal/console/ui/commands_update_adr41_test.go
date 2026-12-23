package ui

import (
	"encoding/json"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// ADR 0041: the Commands tab words update_agent's result. The agent only starts a check (its
// result is {"check":"started"}); an agent built without a release key answers self_update_off,
// which says what to do instead.
func TestUpdateAgentCommandDetail(t *testing.T) {
	t.Parallel()
	cmd := func(result string) store.Command {
		return store.Command{Type: store.CommandUpdateAgent, Result: json.RawMessage(result)}
	}
	for _, c := range []struct{ status, result, want string }{
		{"succeeded", `{"check":"started"}`, "Update check started."},
		{"failed", `{"reason":"self_update_off"}`, "This agent was built without a release key; update it with your RMM."},
		{"failed", `{"reason":"failed"}`, "The command failed."},
		{"queued", ``, "Waiting for the device to check in."},
	} {
		if got := commandDetail(cmd(c.result), c.status); got != c.want {
			t.Errorf("%s %s: %q, want %q", c.status, c.result, got, c.want)
		}
	}
	if commandLabel(store.CommandUpdateAgent) != "Update agent" {
		t.Errorf("label %q", commandLabel(store.CommandUpdateAgent))
	}
}
