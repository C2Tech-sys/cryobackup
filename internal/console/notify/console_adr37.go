package notify

import (
	"strings"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// Critical conditions of the console itself (ADR 0037). A critical banner opens an alarm episode of
// the subject "console" and is mailed through the same batches as a device's alarm, once it has
// stood for ConsoleMailAfter; one recovery notice follows when it ends. The episode's alarm type is
// the banner id, except C05, which is one id for two certificates: "C05.gateway", "C05.agent_listener".

const (
	// ConsoleMailAfter is how long a console episode must have been open before its alert is due
	// (the restart of an upgrade, or one failed probe, stays out of the mailbox). The heartbeat ping
	// is withheld by the same age of a C03 episode (jobs.HeartbeatPing).
	ConsoleMailAfter = 2 * time.Minute
	// ConsoleSettle is how long after the console starts an open console episode is kept open
	// whatever the view shows: the probes' failure counts live in memory and start again from zero,
	// so a condition that stands looks gone for a while.
	ConsoleSettle = 5 * time.Minute
)

// consoleClass is what the notifier does with a critical banner.
type consoleClass int

const (
	// consoleNone: no episode (C10 and C00 are warnings by design).
	consoleNone consoleClass = iota + 1
	// consoleEpisodeOnly: an episode that is never mailed. C03 (alert e-mail cannot be delivered): the
	// message would go through the relay that fails, and each failed attempt would feed the same
	// banner. C06 (alerting is stalled): the job that would mail it is the one that stalled. The
	// outside monitor reports both (the heartbeat ping is withheld for them).
	consoleEpisodeOnly
	// consoleMails: every other critical banner, a banner this code does not know included. Silence
	// is the wrong default (ADR 0037 decision 7).
	consoleMails
)

// consoleClassOf is the class of the banner id base.
func consoleClassOf(base string) consoleClass {
	switch base {
	case "C10", "C00":
		return consoleNone
	case "C03", "C06":
		return consoleEpisodeOnly
	}
	return consoleMails
}

// ConsoleAlarmType is the alarm type of the episode a banner opens: its id, and for C05 the id and
// the certificate it is about.
func ConsoleAlarmType(b state.Banner) string {
	if b.ID == "C05" && b.Subject != "" {
		return b.ID + "." + b.Subject
	}
	return b.ID
}

// splitConsoleAlarm is the banner id and the subject of a console alarm type ("C05.gateway").
func splitConsoleAlarm(alarm string) (base, subject string) {
	base, subject, _ = strings.Cut(alarm, ".")
	return base, subject
}

// hiddenBy lists the banners whose presence explains why a console alarm's own banner is gone: the
// condition is still there, the console just cannot see it. The gateway's certificate is judged only
// while the gateway probe passes (C01, C01b); the agent listener's only while its probe does (C04,
// C04b); the storage probe goes through the maintenance worker (C07, C07b); C08 is not raised while
// the load is partial (C09); C14 gives way to "no digest recipient" (C20); the worker's drill mode
// cannot be read while the worker is down (C07) or does not say (worker_mode_unknown).
var hiddenBy = map[string][]string{
	"C05.gateway":          {"C01", "C01b"},
	"C05.agent_listener":   {"C04", "C04b"},
	"C02":                  {"C07", "C07b"},
	"C08":                  {"C09"},
	"C14":                  {"C20"},
	"worker_mode_mismatch": {"worker_mode_unknown", "C07", "C07b"},
}

// settleOf is the ConsoleSettle of an alarm type whose banner takes longer than that to come back
// after a start. C04 needs the agent probe's own grace (5 min) from its first failed run, which is
// after the start. host_stalled's history is in memory (a restart forgets every stall, and the
// banner with it) and covers 24 h. Not in the table: ConsoleSettle.
var settleOf = map[string]time.Duration{
	"C04":          ConsoleSettle + 2*time.Minute,
	"host_stalled": 24 * time.Hour,
}

// consoleKeys is the console part of the input of SyncEpisodes: every critical banner of v that
// opens an episode, and every open console episode the view cannot be taken to have resolved
// (keepOpen). Not knowing is no recovery (ADR 0037 decision 3).
func consoleKeys(v state.FleetView, open []store.Episode, startedAt time.Time) []store.EpisodeKey {
	var keys []store.EpisodeKey
	seen := map[string]bool{}
	add := func(alarm string) {
		if !seen[alarm] {
			seen[alarm] = true
			keys = append(keys, store.EpisodeKey{SubjectType: store.EpisodeConsole, SubjectID: store.ConsoleSubjectID, AlarmType: alarm})
		}
	}
	for _, b := range v.Banners {
		alarm := ConsoleAlarmType(b)
		if b.Severity >= state.SeverityCritical && consoleClassOf(b.ID) != consoleNone && store.ValidConsoleAlarmType(alarm) {
			add(alarm)
		}
	}
	for _, e := range open {
		if e.SubjectType == store.EpisodeConsole && keepOpen(e.AlarmType, v, startedAt) {
			add(e.AlarmType)
		}
	}
	return keys
}

// keepOpen reports whether the open console episode of alarm stays open although its critical
// banner is not in v: the view still shows the condition at any severity, or its "not checked"
// twin, or the condition that hides it, or the console started so recently that its probes have
// not had their say.
func keepOpen(alarm string, v state.FleetView, startedAt time.Time) bool {
	base, subject := splitConsoleAlarm(alarm)
	hiders := hiddenBy[alarm]
	for _, b := range v.Banners {
		switch {
		case b.ID == base || b.ID == base+"b":
			if subject == "" || b.Subject == subject {
				return true
			}
		default:
			for _, h := range hiders {
				if b.ID == h {
					return true
				}
			}
		}
	}
	if startedAt.IsZero() {
		return false // the start is unknown: no settle window
	}
	settle, ok := settleOf[base]
	if !ok {
		settle = ConsoleSettle
	}
	return v.ComputedAt.Before(startedAt.Add(settle))
}

// consoleMailed reports whether the alert of a console episode is ever mailed.
func consoleMailed(alarm string) bool {
	base, _ := splitConsoleAlarm(alarm)
	return consoleClassOf(base) == consoleMails
}

// consoleDue reports whether the alert of the open episode e may go out in a pass at at: it has been
// open for ConsoleMailAfter, and v shows its banner as critical now. The second half matters because
// keepOpen holds an episode open without its critical banner: the first pass after an upgrade can see
// the worker down, and the settle window then keeps that episode open after the worker answered.
func consoleDue(e store.Episode, v state.FleetView, at time.Time) bool {
	if e.OpenedAt.Add(ConsoleMailAfter).After(at) {
		return false
	}
	for _, b := range v.Banners {
		if b.Severity >= state.SeverityCritical && ConsoleAlarmType(b) == e.AlarmType {
			return true
		}
	}
	return false
}

// consoleText is the text of the banner of a console alarm in v: the one with its id (and, for C05,
// its subject), at any severity. Empty when the view no longer has it.
func consoleText(v state.FleetView, alarm string) string {
	base, subject := splitConsoleAlarm(alarm)
	for _, b := range v.Banners {
		if b.ID == base && (subject == "" || b.Subject == subject) {
			return strings.Join(strings.Fields(b.Text), " ")
		}
	}
	return ""
}
