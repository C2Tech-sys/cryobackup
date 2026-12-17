package jobs

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/notify"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// consoleEpisode opens the console episode of alarm (and closes any other) as one evaluator
// pass would: opened age ago.
func (r *hbRig) consoleEpisode(t *testing.T, alarm string, age time.Duration) {
	t.Helper()
	keys := []store.EpisodeKey{{SubjectType: store.EpisodeConsole, SubjectID: store.ConsoleSubjectID, AlarmType: alarm}}
	if _, err := r.st.SyncEpisodes(context.Background(), store.ScopeAll(), keys, r.now.Add(-age)); err != nil {
		t.Fatal(err)
	}
}

func (r *hbRig) endConsoleEpisodes(t *testing.T) {
	t.Helper()
	if _, err := r.st.SyncEpisodes(context.Background(), store.ScopeAll(), nil, *r.now); err != nil {
		t.Fatal(err)
	}
}

// ADR 0037 decision 5: the ping is withheld, with the class mail_failing, once an open C03 episode
// is two minutes old (1:59 sends, 2:00 withholds), and goes out again when C03 ends.
func TestHeartbeatPingWithheldWhileMailFailsThenResumes(t *testing.T) {
	rig := newHBRig(t)
	ctx := context.Background()
	srv, hits := hbServer(t, func(http.ResponseWriter, *http.Request) {})
	j := rig.job(secretURL(srv.URL))
	rig.evaluator(t, "ok", 0)

	rig.consoleEpisode(t, "C03", notify.ConsoleMailAfter-time.Second)
	if err := j.Run(ctx); err != nil || hits.Load() != 1 {
		t.Fatalf("C03 open for 1:59: %q, %d requests", classOfErr(err), hits.Load())
	}
	*rig.now = rig.now.Add(time.Second) // 2:00
	rig.evaluator(t, "ok", 0)
	if err := j.Run(ctx); classOfErr(err) != ClassMailFailing || hits.Load() != 1 {
		t.Fatalf("C03 open for 2:00: %q, %d requests", classOfErr(err), hits.Load())
	}
	if f := j.Facts(); !f.Withheld || f.ConsecutiveFailures != 0 {
		t.Fatalf("facts %+v", f)
	}
	*rig.now = rig.now.Add(time.Hour)
	rig.evaluator(t, "ok", 0)
	if err := j.Run(ctx); classOfErr(err) != ClassMailFailing || hits.Load() != 1 {
		t.Fatalf("C03 open for an hour: %q, %d requests", classOfErr(err), hits.Load())
	}
	rig.endConsoleEpisodes(t) // the relay accepted a message: C03 ended
	if err := j.Run(ctx); err != nil || hits.Load() != 2 {
		t.Fatalf("after C03 ended: %q, %d requests", classOfErr(err), hits.Load())
	}
	if f := j.Facts(); f.Withheld {
		t.Fatalf("facts after resuming %+v", f)
	}
}

// Every other console condition leaves the ping alone, whatever its age: a gateway outage is not a
// reason to go silent toward the outside monitor.
func TestHeartbeatPingNotWithheldByOtherConsoleConditions(t *testing.T) {
	rig := newHBRig(t)
	ctx := context.Background()
	srv, hits := hbServer(t, func(http.ResponseWriter, *http.Request) {})
	j := rig.job(secretURL(srv.URL))
	rig.evaluator(t, "ok", 0)
	for i, alarm := range []string{"C01", "C02", "C04", "C06", "C07", "C03b", "C03.gateway"} {
		rig.consoleEpisode(t, alarm, 3*time.Hour)
		if err := j.Run(ctx); err != nil || hits.Load() != int64(i+1) {
			t.Fatalf("with %s open: %q, %d requests", alarm, classOfErr(err), hits.Load())
		}
	}
	rig.endConsoleEpisodes(t)
	// A C03 that has ended long ago is no reason either.
	rig.consoleEpisode(t, "C03", 3*time.Hour)
	rig.endConsoleEpisodes(t)
	if err := j.Run(ctx); err != nil {
		t.Fatalf("with a closed C03: %q", classOfErr(err))
	}
}

// A read error of the episodes withholds too, like an unreadable evaluator row.
func TestHeartbeatPingWithheldWhenTheEpisodesCannotBeRead(t *testing.T) {
	rig := newHBRig(t)
	ctx := context.Background()
	srv, hits := hbServer(t, func(http.ResponseWriter, *http.Request) {})
	j := rig.job(secretURL(srv.URL))
	rig.evaluator(t, "ok", 0)
	if err := rig.st.Write(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`DROP TABLE alarm_episodes`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	err := j.Run(ctx)
	if err == nil || classOfErr(err) == ClassMailFailing || hits.Load() != 0 || !j.Facts().Withheld {
		t.Fatalf("unreadable episodes: err %v, %d requests, facts %+v", err, hits.Load(), j.Facts())
	}
}
