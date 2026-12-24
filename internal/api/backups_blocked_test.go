package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestHeartbeatBackupsBlocked(t *testing.T) {
	h := HeartbeatRequest{AgentVersion: "0.5.0", DeviceTime: time.Now(), ServiceState: ServiceIdle}
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "backups_blocked") {
		t.Errorf("an unblocked heartbeat carries the field: %s", b)
	}
	for _, v := range []BackupsBlocked{"", BlockedJournal, BlockedStateDir, BlockedRestic, BlockedRepoKey} {
		h.BackupsBlocked = v
		if err := h.Validate(); err != nil {
			t.Errorf("%q refused: %v", v, err)
		}
	}
	h.BackupsBlocked = "disk"
	if err := h.Validate(); err == nil || !strings.Contains(err.Error(), "backups_blocked") {
		t.Errorf("an unknown reason passed: %v", err)
	}
}
