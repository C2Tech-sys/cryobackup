package cli

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/console/mail"
	"github.com/c2tech-sys/cryobackup/internal/console/notify"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/logx"
)

// ADR 0037 decision 3 (M3): a worker whose drill mode disagrees with the console's is a critical alarm,
// and a worker that stops (the ping fails) is not a match. Through the real workerMode, health.Evaluator,
// Notifier and store, on a fake clock.
func TestWorkerModeAlarmSurvivesTheWorkerStopping(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	st, err := store.OpenMemory(ctx, clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	adm, err := st.CreateAdmin(ctx, store.Admin{Username: "root", Email: "root@example.test", Role: "owner", PasswordHash: "$argon2id$test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRecipient(ctx, store.ScopeAll(), store.RecipientInput{Name: "Ops", Address: "ops@example.test", Alerts: true, Recoveries: true},
		store.AuditActor{AdminID: adm.ID, Username: "root", Method: "api"}); err != nil {
		t.Fatal(err)
	}
	fake := mail.NewFakeSender()
	log := logx.New(&strings.Builder{}, logx.LevelDebug)
	n := &notify.Notifier{Store: st, Configured: true, Log: log,
		Dispatch: &notify.Dispatcher{Store: st, Sender: fake, From: "CryoBackup <c@example.test>", Log: log}}

	yes, no := true, false
	var worker *bool // what the worker's ping says
	var pingErr error
	wm := &workerMode{ping: func(context.Context) (adminpath.PingResult, error) {
		return adminpath.PingResult{Drill: worker}, pingErr
	}, drill: false, clock: clock, log: log}
	ev := &health.Evaluator{Store: st, Clock: clock, MasterLoaded: func() bool { return true }, WorkerMode: wm.Banners}
	pass := func() {
		t.Helper()
		f, err := ev.Alarms(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := n.Pass(ctx, f.View); err != nil {
			t.Fatal(err)
		}
	}
	minutes := func(k int) {
		for i := 0; i < k; i++ {
			now = now.Add(time.Minute)
			pass()
		}
	}
	subjects := func() string {
		var s []string
		for _, m := range fake.Sent() {
			s = append(s, m.Subject)
		}
		return strings.Join(s, "|")
	}

	worker = &yes // a production console, a worker in drill mode
	minutes(4)
	if got := subjects(); got != "[CryoBackup] Worker drill mode mismatch" {
		t.Fatalf("the mismatch: %q", got)
	}
	pingErr = errors.New("worker stopped") // the worker is stopped to be fixed: no banner, no match
	minutes(6)
	if got := subjects(); got != "[CryoBackup] Worker drill mode mismatch" {
		t.Fatalf("while the worker is stopped: %q, want no recovery", got)
	}
	pingErr, worker = nil, &no // it comes back in production mode: the mismatch is over
	minutes(2)
	if got := subjects(); got != "[CryoBackup] Worker drill mode mismatch|[CryoBackup] Resolved: worker drill mode mismatch" {
		t.Fatalf("after the fix: %q, want one recovery", got)
	}

	// A mismatch that ends before it was mailed, behind a stopped worker, is never mailed either.
	worker = &yes
	minutes(1)
	pingErr = errors.New("worker stopped")
	minutes(5)
	pingErr, worker = nil, &no
	minutes(3)
	if got := subjects(); strings.Count(got, "|") != 1 {
		t.Fatalf("an unmailed mismatch produced mail: %q", got)
	}
}
