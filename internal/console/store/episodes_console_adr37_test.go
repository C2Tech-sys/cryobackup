package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func consoleKey(alarm string) EpisodeKey {
	return EpisodeKey{SubjectType: EpisodeConsole, SubjectID: ConsoleSubjectID, AlarmType: alarm}
}

// ADR 0037: the console is a subject. Its episode has no device and no customer, one open episode
// per alarm type, and comes back from the readers with the subject id "console".
func TestConsoleEpisodesOpenReadAndClose(t *testing.T) {
	w := seed(t)
	all := ScopeAll()
	r := must[EpisodeSync](t)(w.s.SyncEpisodes(w.ctx, all, []EpisodeKey{consoleKey("C01"), consoleKey("C05.gateway"), epKey(w.devA.ID, "FAILED")}, t0))
	if len(r.Opened) != 3 || len(r.Skipped) != 0 {
		t.Fatalf("sync %+v", r)
	}
	e := r.Opened[0]
	if e.SubjectType != EpisodeConsole || e.SubjectID != ConsoleSubjectID || e.CustomerID != "" || e.AlarmType != "C01" || !e.OpenedAt.Equal(t0) || !e.StateSince.Equal(t0) || !e.Open() {
		t.Fatalf("opened %+v", e)
	}
	open := must[[]Episode](t)(w.s.ListOpenEpisodes(w.ctx, all))
	if len(open) != 3 {
		t.Fatalf("open %+v", open)
	}
	for _, e := range open {
		if e.SubjectType == EpisodeConsole && (e.SubjectID != ConsoleSubjectID || e.CustomerID != "") {
			t.Errorf("read back %+v", e)
		}
	}
	// Idempotent; one open episode per alarm type.
	w.clk.Advance(time.Minute)
	if again := must[EpisodeSync](t)(w.s.SyncEpisodes(w.ctx, all, []EpisodeKey{consoleKey("C01"), consoleKey("C05.gateway"), epKey(w.devA.ID, "FAILED")}, w.clk.Now())); len(again.Opened)+len(again.Closed) != 0 {
		t.Fatalf("second sync %+v", again)
	}
	// One ends, the others stay; a console alarm named like a device state is its own.
	r = must[EpisodeSync](t)(w.s.SyncEpisodes(w.ctx, all, []EpisodeKey{consoleKey("C05.gateway"), consoleKey("FAILED"), epKey(w.devA.ID, "FAILED")}, w.clk.Now()))
	if len(r.Closed) != 1 || r.Closed[0].AlarmType != "C01" || len(r.Opened) != 1 || r.Opened[0].AlarmType != "FAILED" || r.Opened[0].SubjectType != EpisodeConsole {
		t.Fatalf("sync %+v", r)
	}
	// A mark and a recovery work on them like on any episode.
	ids := []string{r.Closed[0].ID}
	if n := must[int](t)(w.s.MarkEpisodesNotified(w.ctx, all, ids, t0)); n != 1 {
		t.Fatalf("marked %d", n)
	}
	due := must[[]Episode](t)(w.s.ListRecoveryDueEpisodes(w.ctx, all))
	if len(due) != 1 || due[0].ID != ids[0] || due[0].SubjectType != EpisodeConsole {
		t.Fatalf("recovery due %+v", due)
	}
	if n := must[int](t)(w.s.MarkRecoveryNotified(w.ctx, all, ids, w.clk.Now())); n != 1 {
		t.Fatalf("recovery marked %d", n)
	}
}

// The shape of a console alarm type is checked, a list is not: any banner id is accepted, and
// nothing that is not one.
func TestConsoleAlarmTypeShape(t *testing.T) {
	w := seed(t)
	for _, good := range []string{"C01", "C05.agent_listener", "host_stalled", "purge_not_finished", "C99", "x", strings.Repeat("a", 40)} {
		if r, err := w.s.SyncEpisodes(w.ctx, ScopeAll(), []EpisodeKey{consoleKey(good)}, t0); err != nil || len(r.Opened) != 1 {
			t.Errorf("%q: %+v, %v", good, r, err)
		}
	}
	before := must[[]Episode](t)(w.s.ListOpenEpisodes(w.ctx, ScopeAll()))
	for _, bad := range []string{"", "a b", "C01/x", "C01;", "C0\u00e9", "C01\n", strings.Repeat("a", 41), "../x"} {
		_, err := w.s.SyncEpisodes(w.ctx, ScopeAll(), []EpisodeKey{consoleKey("C42"), consoleKey(bad)}, t0)
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: err = %v, want a validation error", bad, err)
		}
	}
	if after := must[[]Episode](t)(w.s.ListOpenEpisodes(w.ctx, ScopeAll())); len(after) != len(before) {
		t.Errorf("a refused sync changed the episodes: %d -> %d", len(before), len(after))
	}
	// The subject id of the console is fixed.
	_, err := w.s.SyncEpisodes(w.ctx, ScopeAll(), []EpisodeKey{{SubjectType: EpisodeConsole, SubjectID: w.custA.ID, AlarmType: "C01"}}, t0)
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("console episode of another subject id: %v", err)
	}
	// The device and customer vocabularies stay lists, and the console has none.
	if EpisodeAlarmTypes(EpisodeConsole) != nil {
		t.Error("EpisodeAlarmTypes(console) is not nil")
	}
	if _, err := w.s.SyncEpisodes(w.ctx, ScopeAll(), []EpisodeKey{{SubjectType: EpisodeDevice, SubjectID: w.devA.ID, AlarmType: "C01"}}, t0); err == nil {
		t.Error("a device episode of alarm type C01 was accepted")
	}
}

// A scope that is not ScopeAll never sees, opens or closes console episodes.
func TestConsoleEpisodesBelongToScopeAllOnly(t *testing.T) {
	w := seed(t)
	all := ScopeAll()
	must[EpisodeSync](t)(w.s.SyncEpisodes(w.ctx, all, []EpisodeKey{consoleKey("C01"), epKey(w.devA.ID, "FAILED")}, t0))
	scoped := ScopeOf(w.custA.ID)

	// A customer-scoped sync that does not list the console's alarm must not close it...
	r := must[EpisodeSync](t)(w.s.SyncEpisodes(w.ctx, scoped, nil, t0.Add(time.Minute)))
	if len(r.Closed) != 1 || r.Closed[0].SubjectType != EpisodeDevice {
		t.Fatalf("scoped sync closed %+v", r.Closed)
	}
	// ... and one that lists a console key opens nothing: it is skipped, counted, not an error.
	r = must[EpisodeSync](t)(w.s.SyncEpisodes(w.ctx, scoped, []EpisodeKey{consoleKey("C07")}, t0.Add(time.Minute)))
	if len(r.Opened) != 0 || len(r.Skipped) != 1 {
		t.Fatalf("scoped sync of a console key: %+v", r)
	}
	if n := len(must[[]Episode](t)(w.s.ListOpenEpisodes(w.ctx, all))); n != 1 {
		t.Fatalf("%d open episodes after the scoped syncs, want the console's one", n)
	}
	// Every list call of a customer scope leaves them out; ScopeAll has them.
	id := must[[]Episode](t)(w.s.ListOpenEpisodes(w.ctx, all))[0].ID
	for _, sc := range []Scope{scoped, ScopeOf(w.custA.ID, w.custB.ID), ScopeOf()} {
		for name, list := range map[string]func() ([]Episode, error){
			"open":       func() ([]Episode, error) { return w.s.ListOpenEpisodes(w.ctx, sc) },
			"unnotified": func() ([]Episode, error) { return w.s.ListUnnotifiedEpisodes(w.ctx, sc) },
		} {
			if got, err := list(); err != nil || len(got) != 0 {
				t.Errorf("scope %v %s lists %+v, %v", sc, name, got, err)
			}
		}
		if _, err := w.s.MarkEpisodesNotified(w.ctx, sc, []string{id}, t0); !errors.Is(err, ErrNotFound) {
			t.Errorf("scope %v marked a console episode: %v", sc, err)
		}
	}
	if got := must[[]Episode](t)(w.s.ListUnnotifiedEpisodes(w.ctx, all)); len(got) != 1 || got[0].ID != id {
		t.Fatalf("ScopeAll lists %+v", got)
	}
	// Closed and mailed, the recovery list is the same.
	must[int](t)(w.s.MarkEpisodesNotified(w.ctx, all, []string{id}, t0))
	must[EpisodeSync](t)(w.s.SyncEpisodes(w.ctx, all, nil, t0.Add(2*time.Minute)))
	if got := must[[]Episode](t)(w.s.ListRecoveryDueEpisodes(w.ctx, scoped)); len(got) != 0 {
		t.Errorf("a customer scope lists the console's recovery: %+v", got)
	}
	if got := must[[]Episode](t)(w.s.ListRecoveryDueEpisodes(w.ctx, all)); len(got) != 1 {
		t.Errorf("ScopeAll recovery list: %+v", got)
	}
}

// A console alarm cannot be acknowledged or snoozed (decision 6), whatever its type is called.
func TestConsoleEpisodesAreNotAcknowledgeable(t *testing.T) {
	w := seed(t)
	must[EpisodeSync](t)(w.s.SyncEpisodes(w.ctx, ScopeAll(), []EpisodeKey{consoleKey("C01"), consoleKey("FAILED"), consoleKey("MISSING")}, t0))
	actor := AuditActor{Username: "root", Method: "api"}
	for _, in := range []AckInput{
		{SubjectType: EpisodeConsole, SubjectID: ConsoleSubjectID, AlarmType: "C01"},
		{SubjectType: EpisodeConsole, SubjectID: ConsoleSubjectID, AlarmType: "failed"},
		{SubjectType: EpisodeDevice, SubjectID: w.devA.ID, AlarmType: "failed"}, // the device has none open: a console FAILED does not count
		{SubjectType: EpisodeCustomer, SubjectID: w.custA.ID, AlarmType: "missing_customer"},
	} {
		if _, err := w.s.CreateAck(w.ctx, ScopeAll(), in, actor); err == nil {
			t.Errorf("acknowledged %+v", in)
		}
	}
}
