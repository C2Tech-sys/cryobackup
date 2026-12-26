package diag

import (
	"context"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/config"
	"github.com/c2tech-sys/cryobackup/internal/agent/scheduler"
	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// ADR 0043: status follows the agent's rule. After a failed run from a clock that was far ahead the
// next backup is due now, not when the clock gets there.
func TestStatusAfterAClockSetBack(t *testing.T) {
	ctx := context.Background()
	stubVerdict(t, config.Verdict{}, false, nil)
	dir, jr := enrolledWithPolicy(t)
	start := now.Add(25 * time.Hour)
	fin := start.Add(time.Minute)
	if err := jr.InsertFinished(ctx, api.RunRecord{ID: "01JA0000000000000000000001", Kind: restic.KindBackup, Trigger: api.TriggerSchedule,
		StartedAt: start, FinishedAt: &fin, Outcome: restic.OutcomeFailed, ErrorClass: restic.ClassInternal, Attempt: 1}); err != nil {
		t.Fatal(err)
	}
	rep, err := Status(ctx, dir, now)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.NextDue.Equal(now) || rep.NextDueReason != scheduler.ReasonRetry {
		t.Fatalf("next due %v (%s), want now (retry)", rep.NextDue, rep.NextDueReason)
	}
}
