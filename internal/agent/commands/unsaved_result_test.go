package commands

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/agent/journal"
	"github.com/c2tech-sys/cryobackup/internal/api"
)

// A command whose result the journal could not take has run all the same (UP-I,
// ADR 0042). The console delivers it again every two minutes until it hears a
// result: that must not press Back up now again.
func TestACommandWhoseResultIsNotSavedDoesNotRunAgain(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "j.db")
	jr, err := journal.Open(ctx, journal.Options{Path: path, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer jr.Close()
	e, c, _ := fixture(t)
	e.Journal = jr
	exec := func(q string) {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TRIGGER full BEFORE UPDATE ON commands BEGIN SELECT RAISE(ABORT, 'disk full'); END")
	press := cmd(1, api.CommandBackupNow, "")
	for range 3 {
		if _, err := e.Execute(ctx, press); err == nil {
			t.Fatal("a result that was not saved is reported as saved")
		}
	}
	if c.backupNow != 1 {
		t.Fatalf("Back up now ran %d times for one press", c.backupNow)
	}
	exec("DROP TRIGGER full")
	res, err := e.Execute(ctx, press)
	if err != nil || res.Status != api.CommandSucceeded || string(res.Result) != `{"started":true}` {
		t.Fatalf("result after the recovery = %+v (%s), %v", res, res.Result, err)
	}
	row, ok, err := jr.Command(ctx, press.ID)
	if err != nil || !ok || row.Status != string(api.CommandSucceeded) || c.backupNow != 1 {
		t.Fatalf("row = %+v, %v; Back up now ran %d times", row, err, c.backupNow)
	}
	if _, err := e.Execute(ctx, cmd(2, api.CommandBackupNow, "")); err != nil || c.backupNow != 2 {
		t.Fatalf("a second press: %v, ran %d times", err, c.backupNow)
	}
}
