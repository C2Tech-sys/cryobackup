package state

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Thresholds of the probe-driven console conditions (architecture §4.6). They
// are the spec's proposed values, kept as named constants so a reader can find
// them; none is operator-specific.
const (
	// DefaultProberInterval is the health-prober period (§5.7) used when ProbeFacts.ProberInterval is zero.
	DefaultProberInterval = 60 * time.Second
	// ProbeStaleIntervals: a probe whose newest run is older than this many intervals is "not checked".
	ProbeStaleIntervals = 3

	// GatewayFailuresToAlarm raises C01 (about 3 min at the default interval).
	GatewayFailuresToAlarm = 3
	// StorageFailuresToAlarm raises C02.
	StorageFailuresToAlarm = 2
	// WorkerStoreFailuresToCritical raises C11 critical: the worker's own database reads failing on this
	// many storage probes in a row. The same rule as storage, so one transient failure does not page.
	WorkerStoreFailuresToCritical = StorageFailuresToAlarm
	// SMTPFailuresToAlarm raises C03 for failed sends or failed probes in a row.
	SMTPFailuresToAlarm = 3
	// SMTPPendingWithoutSend raises C03 when alerts are pending and nothing was delivered for this long.
	SMTPPendingWithoutSend = 24 * time.Hour
	// SMTPPendingMinAge is how old the oldest pending alert must be before "pending and nothing
	// delivered" raises C03: a console that has just queued its first alert has nothing delivered and
	// something pending for the minute before it goes out, and that is not a failure. It is the
	// schedule's third retry delay, so a message that is still waiting after the first two retries
	// has had its chance.
	SMTPPendingMinAge = 15 * time.Minute

	// CertWarnDays and CertCritDays are the C05 thresholds (warn under 21 days, critical under 7).
	CertWarnDays = 21
	CertCritDays = 7

	// DefaultEvaluatorPeriod is the alarm-evaluator period (§5.7); C06 fires after EvaluatorStalledPeriods of them.
	DefaultEvaluatorPeriod  = 60 * time.Second
	EvaluatorStalledPeriods = 3

	// MaintenanceSchedulerStale raises C07 when the maintenance scheduler has not finished for this long.
	MaintenanceSchedulerStale = 30 * time.Minute

	// DefaultRefreshInterval is the page refresh interval (the design's fallback poll) used when
	// ViewFacts.RefreshInterval is zero; C10 fires after StaleViewIntervals of them.
	DefaultRefreshInterval = 30 * time.Second
	StaleViewIntervals     = 2

	// DBFreeDiskPct, DBWALLimit and DBSelfBackupMaxAge are the C11 thresholds.
	DBFreeDiskPct      = 10
	DBWALLimit         = 1 << 30
	DBSelfBackupMaxAge = 26 * time.Hour
	// DBSelfBackupVerifyMaxAge: the self-backup is verified weekly; a backup present with no verify
	// verdict for longer than a week and a day (counted from the first backup while there is none
	// yet) is C11 critical. The console's store names the same value store.SelfBackupVerifyStale.
	DBSelfBackupVerifyMaxAge = 8 * 24 * time.Hour

	// DigestGrace raises C14 when no digest was sent by digest_local_time plus this.
	DigestGrace = 30 * time.Minute

	// QuotaWarnPct, QuotaCritPct and QuotaProjectionDays are the C15 thresholds.
	QuotaWarnPct        = 80
	QuotaCritPct        = 90
	QuotaProjectionDays = 14

	// FutureSkewAllowed: a recorded check time more than this ahead of now is garbled ("not checked").
	FutureSkewAllowed = 5 * time.Minute
	// IntegrityMaxAge: integrity_check runs at startup and weekly; older than a week and a day is a C11 cause.
	IntegrityMaxAge = 8 * 24 * time.Hour
	// DBMeasureMaxAge: the prober measures free disk and WAL each run (60 s); older than 15 min is a C11 cause.
	DBMeasureMaxAge = 15 * time.Minute
	// QuotaMeasureMaxAge: a target's usage against its soft quota comes from usage-sampler's provider-side
	// listing (M5), which is daily; two listings plus two hours of slack. Older usage is C15b. (The hourly
	// per-device restic stats are repository sizes, not what the provider bills against the quota.)
	QuotaMeasureMaxAge = 50 * time.Hour
	// ReleaseCheckMaxAge: release-check runs every 15 min; three periods without a run is C16b.
	ReleaseCheckMaxAge = 45 * time.Minute
)

// bannerCtx is what every banner rule needs to word its text.
type bannerCtx struct {
	now time.Time
	loc *time.Location
	// doubts collects the conditions this evaluation cannot rule out (FleetView.InDoubt). Nil (the
	// tests of one rule) drops them.
	doubts *[]Doubt
}

// doubt records that the newest evidence cannot rule out the condition id (and subject, for C05).
func (c bannerCtx) doubt(id, subject string) {
	if c.doubts != nil {
		*c.doubts = append(*c.doubts, Doubt{ID: id, Subject: subject})
	}
}

// clock renders t for banner text in the display zone, with the zone's own abbreviation at that instant
// (Go's "MST" layout, the form the digest header uses): "3:04 PM CST" on today's local date,
// "Mon 2 Jan 3:04 PM CST" on any other (a bare clock time from yesterday would read as today). A zone
// without a letters abbreviation prints as Go formats it ("+03"); the abbreviation is read per instant, so
// a summer time reads "CDT" and a winter one "CST".
func (c bannerCtx) clock(t time.Time) string {
	lt, ln := t.In(c.loc), c.now.In(c.loc)
	if ly, lm, ld := lt.Date(); ly == ln.Year() && lm == ln.Month() && ld == ln.Day() {
		return lt.Format("3:04 PM MST")
	}
	return lt.Format("Mon 2 Jan 3:04 PM MST")
}

func minutesOf(d time.Duration) int {
	if d < 0 {
		return 0
	}
	return int(d.Minutes())
}

// probeVerdict is what one ProbeRun says.
type probeVerdict int

const (
	probeOK        probeVerdict = iota
	probeFailing                // enough failures in a row: the condition holds
	probeUnchecked              // never completed, or stopped completing: "not checked"
)

// recorded parses a time the console recorded about its own checks. ok is
// false for NULL, for a garbled value, and for a time more than
// FutureSkewAllowed ahead of now: a check that claims to have run in the future
// proves nothing, so it is "not checked", never healthy.
func recorded(m Millis, now time.Time) (time.Time, bool) {
	t, ok := m.Time()
	if !ok || t.After(now.Add(FutureSkewAllowed)) {
		return time.Time{}, false
	}
	return t, true
}

// garbledWhy is the not-checked reason for a present but unusable timestamp.
const garbledWhy = " time is garbled or in the future"

// judgeProbe reads a ProbeRun. A failure streak at the threshold is the
// condition even when the prober has since stopped (the last evidence is a
// failure); otherwise a probe that never completed, whose newest run time is
// garbled or in the future, or that has not completed for ProbeStaleIntervals
// intervals is unchecked, never healthy, and so is a probe that cannot run
// (Unconfigured) or whose failure count is negative (garbled). why and n word
// the not-checked text.
func judgeProbe(p *ProbeRun, failAfter int, interval time.Duration, now time.Time) (v probeVerdict, why string, n int) {
	switch {
	case p.Unconfigured != "":
		return probeUnchecked, p.Unconfigured, 0
	case p.ConsecutiveFailures < 0:
		return probeUnchecked, "its failure count is garbled", 0
	}
	if p.ConsecutiveFailures >= failAfter {
		return probeFailing, "", 0
	}
	last, ok := recorded(p.LastRunAt, now)
	switch {
	case p.LastRunAt == 0:
		return probeUnchecked, "the health prober has not completed a probe of it yet", 0
	case !ok:
		return probeUnchecked, "its newest probe" + garbledWhy, 0
	}
	if age := now.Sub(last); age > time.Duration(ProbeStaleIntervals)*interval {
		n = minutesOf(age)
		return probeUnchecked, "no probe of it has completed for " + strconv.Itoa(n) + " min", n
	}
	return probeOK, "", 0
}

// passed reports whether the newest run of p passed: judgeProbe found it fresh and without a failure
// (verdict v), and no failure has been counted since the newest pass. A probe below its failure threshold
// is not failing, and it has not passed either.
func passed(v probeVerdict, p *ProbeRun) bool { return v == probeOK && p.ConsecutiveFailures == 0 }

// notChecked is the "not checked" warning of a probe-driven condition.
func notChecked(id, subject, consequence, why string, n int) Banner {
	return Banner{ID: id, Severity: SeverityAlarm, Count: n, Text: subject + " not checked: " + why + ", so " + consequence + "."}
}

// lastOK is the " Last OK h:mm PM CST." tail of a failing-probe banner.
func (c bannerCtx) lastOK(m Millis, never string) (string, time.Time) {
	if t, ok := recorded(m, c.now); ok {
		return " Last OK " + c.clock(t) + ".", t
	}
	return " " + never, time.Time{}
}

// probeBanners derives every probe-driven §4.6 banner from w.Probes, and the conditions the same
// facts cannot rule out (every doubt the rules below record). A nil check raises nothing (doc.go
// "Probe banners"). The device-derived banners (C01 from mass gateway deferral, C13) are added by
// Evaluate.
func probeBanners(w World, now time.Time) ([]Banner, []Doubt) {
	p := &w.Probes
	var doubts []Doubt
	c := bannerCtx{now: now, loc: w.DisplayZone, doubts: &doubts}
	if c.loc == nil {
		c.loc = time.UTC
	}
	iv := p.ProberInterval
	if iv <= 0 {
		iv = DefaultProberInterval
	}
	var out []Banner
	if !p.Wired {
		out = append(out, Banner{ID: "C00", Severity: SeverityAlarm,
			Text: "Console self-checks are not wired: gateway, storage, e-mail and job health are not being monitored."})
	}
	// Each check: present, its rule; absent while Wired, its not-checked warning and the conditions
	// that warning leaves in doubt (a check the loader does not supply rules nothing out). C16 is a
	// warning at most, so it has no condition an alarm episode could depend on.
	type check struct {
		present bool
		run     func() []Banner
		absent  Banner
		doubts  []Doubt
	}
	checks := []check{
		{p.Gateway != nil, func() []Banner { return gatewayBanners(p.Gateway, iv, c) },
			unsupplied("C01b", "Gateway", "an unreachable gateway would go unnoticed"),
			[]Doubt{{ID: "C01"}, {ID: "C05", Subject: SubjectGateway}}},
		{p.Storage != nil, func() []Banner { return storageBanners(p.Storage, iv, c) },
			unsupplied("C02b", "Storage", "storage that cannot be reached from the admin path would go unnoticed"), []Doubt{{ID: "C02"}}},
		{p.SMTP != nil, func() []Banner { return smtpBanners(p.SMTP, iv, c) },
			unsupplied("C03b", "Alert e-mail", "alert e-mail that cannot be delivered would go unnoticed"), []Doubt{{ID: "C03"}}},
		{p.Evaluator != nil, func() []Banner { return evaluatorBanners(p.Evaluator, p.StartedAt, c) },
			unsupplied("C06b", "Alerting", "stalled alerting would go unnoticed"), []Doubt{{ID: "C06"}}},
		{p.Maintain != nil, func() []Banner { return maintainBanners(p.Maintain, p.StartedAt, iv, c) },
			unsupplied("C07b", "Maintenance worker", "a stopped maintenance worker would go unnoticed"), []Doubt{{ID: "C07"}}},
		{p.Database != nil, func() []Banner { return databaseBanners(p.Database, c) },
			Banner{ID: "C11", Severity: SeverityAlarm, Count: 1, Text: "Console database needs attention: database health is not measured."}, []Doubt{{ID: "C11"}}},
		{p.MasterKey != nil, func() []Banner { return masterKeyBanners(p.MasterKey) },
			unsupplied("C12b", "Master key", "an unavailable master key would go unnoticed"), []Doubt{{ID: "C12"}}},
		{p.Digest != nil, func() []Banner { return digestBanners(p.Digest, c) },
			unsupplied("C14b", "Daily digest", "a digest that is never sent would go unnoticed"), []Doubt{{ID: "C14"}}},
		{p.Quota != nil, func() []Banner { return quotaBanners(p.Quota, c) },
			unsupplied("C15b", "Storage quota", "a full quota would go unnoticed"), []Doubt{{ID: "C15"}}},
		{p.Release != nil, func() []Banner { return releaseBanners(p.Release, c) },
			unsupplied("C16b", "Release manifests", "a rejected manifest would go unnoticed"), nil},
		{p.LoginFile != nil, func() []Banner { return loginFileBanners(p.LoginFile, iv, c) },
			unsupplied("C17b", "Gateway login removal", loginFileConsequence), []Doubt{{ID: "C17"}}},
	}
	for _, k := range checks {
		switch {
		case k.present:
			out = append(out, k.run()...)
		case p.Wired:
			out = append(out, k.absent)
			doubts = append(doubts, k.doubts...)
		}
	}
	// The heartbeat ping is optional: no facts, or no URL, raise nothing (no "not checked" warning).
	out = append(out, heartbeatBanners(p.Heartbeat, c)...)
	// View describes the page rendering this view; a caller with no page has none.
	if p.View != nil {
		out = append(out, viewBanners(p.View, w.LoadedAt, c)...)
	}
	return out, doubts
}

// unsupplied is the not-checked warning of a check the loader did not supply although it is Wired.
func unsupplied(id, subject, consequence string) Banner {
	return Banner{ID: id, Severity: SeverityAlarm,
		Text: subject + " not checked: the console does not supply this check, so " + consequence + "."}
}

// storageBanners is C02 from the storage probe through the maintain RPC.
func storageBanners(s *ProbeRun, iv time.Duration, c bannerCtx) []Banner {
	v, why, n := judgeProbe(s, StorageFailuresToAlarm, iv, c.now)
	if !passed(v, s) {
		c.doubt("C02", "") // never run, stale, or failing at or below the threshold: not shown does not mean gone
	}
	switch v {
	case probeFailing:
		tail, at := c.lastOK(s.LastOKAt, "It has never answered a probe.")
		return []Banner{{ID: "C02", Severity: SeverityCritical, Count: s.ConsecutiveFailures, At: at,
			Text: "Storage unreachable from the admin path: retention, restore and usage are impaired." + tail}}
	case probeUnchecked:
		return []Banner{notChecked("C02b", "Storage", "storage that cannot be reached from the admin path would go unnoticed", why, n)}
	}
	return nil
}

// releaseBanners is C16; C16b when release-check never ran, its newest run
// failed, its time is garbled or in the future, or it has not run for
// ReleaseCheckMaxAge.
func releaseBanners(r *ReleaseFacts, c bannerCtx) []Banner {
	if r.NotInBuild {
		return nil
	}
	if r.FailedClass != "" {
		return []Banner{{ID: "C16b", Severity: SeverityAlarm,
			Text: "Release manifests not checked: the newest release-check failed (" + r.FailedClass + "), so a rejected manifest would go unnoticed."}}
	}
	if r.Rejected {
		return []Banner{{ID: "C16", Severity: SeverityAlarm, Text: "Release manifest rejected."}}
	}
	at, ok := recorded(r.CheckedAt, c.now)
	why := ""
	n := 0
	switch {
	case r.CheckedAt == 0:
		why = "release-check has not run"
	case !ok:
		why = "the newest release-check" + garbledWhy
	case c.now.Sub(at) > ReleaseCheckMaxAge:
		n = minutesOf(c.now.Sub(at))
		why = "release-check has not run for " + strconv.Itoa(n) + " min"
	default:
		return nil
	}
	return []Banner{{ID: "C16b", Severity: SeverityAlarm, Count: n,
		Text: "Release manifests not checked: " + why + ", so a rejected manifest would go unnoticed."}}
}

// gatewayBanners is C01 from the gateway probe and the gateway half of C05.
// The certificate is judged only while the probe passes: a failing probe is
// already C01, and an unchecked one is already C01b.
func gatewayBanners(g *ProbeRun, iv time.Duration, c bannerCtx) []Banner {
	v, why, n := judgeProbe(g, GatewayFailuresToAlarm, iv, c.now)
	if !passed(v, g) {
		// C01 may stand without its banner (a probe that has not run, is stale or has failed fewer times than
		// the threshold), and the certificate is not judged at all while the probe does not pass.
		c.doubt("C01", "")
		c.doubt("C05", SubjectGateway)
	}
	switch v {
	case probeFailing:
		tail, at := c.lastOK(g.LastOKAt, "It has never answered a probe.")
		return []Banner{{ID: "C01", Severity: SeverityCritical, Count: g.ConsecutiveFailures, At: at,
			Text: "Gateway unreachable: no agent can back up." + tail}}
	case probeUnchecked:
		return []Banner{notChecked("C01b", "Gateway", "an unreachable gateway would go unnoticed", why, n)}
	}
	na, ok := g.CertNotAfter.Time()
	if !ok {
		c.doubt("C05", SubjectGateway) // the passing run recorded no expiry: the certificate was not judged
		return []Banner{{ID: "C05b", Subject: SubjectGateway, Severity: SeverityAlarm,
			Text: "Gateway certificate not checked: the gateway probe recorded no certificate expiry, so an expiring gateway certificate would go unnoticed."}}
	}
	left := na.Sub(c.now)
	if left <= 0 {
		return []Banner{{ID: "C05", Subject: SubjectGateway, Severity: SeverityCritical, At: na,
			Text: "Gateway certificate has expired: agents cannot back up through it."}}
	}
	days := int(math.Floor(left.Hours() / 24))
	in := "in " + strconv.Itoa(days) + " days"
	switch days {
	case 0:
		in = "in less than a day"
	case 1:
		in = "in 1 day"
	}
	const day = 24 * time.Hour
	switch {
	case left < CertCritDays*day:
		return []Banner{{ID: "C05", Subject: SubjectGateway, Severity: SeverityCritical, Count: days, At: na, Text: "Gateway certificate expires " + in + "."}}
	case left < CertWarnDays*day:
		return []Banner{{ID: "C05", Subject: SubjectGateway, Severity: SeverityAlarm, Count: days, At: na, Text: "Gateway certificate expires " + in + "."}}
	}
	return nil
}

// smtpBanners is C03: three failed sends or probes in a row, a failed test (each until later
// evidence clears it: store.LoadSendFacts), or
// alerts pending (the oldest for at least SMTPPendingMinAge) with nothing delivered for a day. Recent successful delivery
// is evidence too, so an unchecked probe is only a warning when nothing has
// been delivered within the day. With no relay configured C03 is never raised: C03b says so. Beside it, C18 warns that a configured relay
// has no recipient with the alerts switch (ADR 0020 decision 10), and C21 that
// messages failed for good in the last 24 hours.
func smtpBanners(s *SMTPFacts, iv time.Duration, c bannerCtx) []Banner {
	out := smtpDeliveryBanners(s, iv, c)
	if s.NoAlertRecipient && s.Probe.Unconfigured == "" {
		out = append(out, Banner{ID: "C18", Severity: SeverityAlarm, Text: "Alert e-mail has no recipient: alarms are not mailed to anyone."})
	}
	if n := s.Undelivered24h; n > 0 {
		what := strconv.Itoa(n) + " e-mail messages could not"
		if n == 1 {
			what = "1 e-mail message could not"
		}
		out = append(out, Banner{ID: mailUndeliveredID, Severity: SeverityAlarm, Count: n,
			Text: what + " be delivered in the last 24 hours: see the delivery log."})
	}
	return out
}

// mailUndeliveredID is the warning of messages that failed for good in the last 24 hours
// (P20-W2BF): one recipient whose mail never arrives is visible although others' does.
const mailUndeliveredID = "C21"

// smtpDeliveryBanners is the C03 / C03b half of smtpBanners.
func smtpDeliveryBanners(s *SMTPFacts, iv time.Duration, c bannerCtx) []Banner {
	const consequence = "alert e-mail that cannot be delivered would go unnoticed"
	if s.Probe.Unconfigured != "" {
		// No relay: nothing is left to fail, whatever the delivery log says about the sends before the smtp
		// block was removed, and no earlier delivery is evidence. C03b says so and nothing is in doubt (ADR 0037).
		return []Banner{notChecked("C03b", "Alert e-mail", consequence, s.Probe.Unconfigured, 0)}
	}
	v, why, n := judgeProbe(&s.Probe, SMTPFailuresToAlarm, iv, c.now)
	// C03 may stand unshown while the probe has not passed lately or the send facts could not be read.
	if !passed(v, &s.Probe) || s.NotRead != "" {
		c.doubt("C03", "")
	}
	sent, sentOK := recorded(s.LastSendOKAt, c.now)
	recent := sentOK && c.now.Sub(sent) <= SMTPPendingWithoutSend
	failing := s.ConsecutiveSendFailures >= SMTPFailuresToAlarm || s.LastTestFailed || v == probeFailing ||
		(s.PendingAlerts > 0 && !recent && pendingLongEnough(s, c.now))
	if failing {
		b := Banner{ID: "C03", Severity: SeverityCritical, Count: s.ConsecutiveSendFailures,
			Text: "Alert e-mail cannot be delivered: alarms may go unnoticed."}
		if sentOK {
			b.Text += " Last send " + c.clock(sent) + "."
			b.At = sent
		} else {
			b.Text += " No alert e-mail has been delivered yet."
		}
		return []Banner{b}
	}
	if s.NotRead != "" {
		return []Banner{notChecked("C03b", "Alert e-mail", consequence, s.NotRead, 0)}
	}
	if v == probeUnchecked && !recent {
		return []Banner{notChecked("C03b", "Alert e-mail", consequence, why, n)}
	}
	return nil
}

// pendingLongEnough reports whether the oldest pending alert has waited SMTPPendingMinAge. An age
// that is unknown (zero) or garbled (further ahead than the tolerated clock skew) cannot clear the
// alert of the doubt, so it counts: a check that cannot tell is an alarm, never silence.
func pendingLongEnough(s *SMTPFacts, now time.Time) bool {
	queued, ok := recorded(s.OldestPendingAt, now)
	if !ok {
		return true
	}
	return now.Sub(queued) >= SMTPPendingMinAge
}

// jobVerdict reads a job heartbeat: stalled once the newest finish is older than
// stalledAfter; a job that never finished is "not yet" within stalledAfter of the
// process start and stalled after it, or at once when the start is unknown. A
// finish time that is garbled or in the future proves nothing: garbled.
func jobVerdict(j *JobFacts, stalledAfter time.Duration, startedAt Millis, now time.Time) (stalled, notYet, garbled bool, last time.Time, hasLast bool) {
	if j.LastFinishedAt != 0 {
		last, ok := recorded(j.LastFinishedAt, now)
		if !ok {
			return false, false, true, time.Time{}, false
		}
		return now.Sub(last) > stalledAfter, false, false, last, true
	}
	if start, ok := recorded(startedAt, now); ok && now.Sub(start) <= stalledAfter {
		return false, true, false, time.Time{}, false
	}
	return true, false, false, time.Time{}, false
}

// evaluatorBanners is C06.
func evaluatorBanners(j *JobFacts, startedAt Millis, c bannerCtx) []Banner {
	period := j.Period
	if period <= 0 {
		period = DefaultEvaluatorPeriod
	}
	stalled, notYet, garbled, last, hasLast := jobVerdict(j, EvaluatorStalledPeriods*period, startedAt, c.now)
	const lead = "Alerting is stalled: this view and notifications may be stale."
	if garbled || notYet {
		c.doubt("C06", "")
	}
	switch {
	case garbled:
		return []Banner{notChecked("C06b", "Alerting", "stalled alerting would go unnoticed", "the evaluator's newest finish"+garbledWhy, 0)}
	case stalled && hasLast:
		return []Banner{{ID: "C06", Severity: SeverityCritical, At: last, Count: minutesOf(c.now.Sub(last)),
			Text: lead + " Last evaluation " + c.clock(last) + "."}}
	case stalled:
		return []Banner{{ID: "C06", Severity: SeverityCritical, Text: lead + " No evaluation has finished since the console started."}}
	case notYet:
		return []Banner{{ID: "C06b", Severity: SeverityAlarm,
			Text: "Alerting has not run yet: the first evaluation has not finished, so alarms are not raised until it does."}}
	}
	return nil
}

// maintainBanners is C07: the RPC socket did not answer its newest probe, or the
// maintenance scheduler has not finished for 30 min. At most one C07 and, when
// there is no C07, one C07b.
func maintainBanners(m *MaintainFacts, startedAt Millis, iv time.Duration, c bannerCtx) []Banner {
	const lead = "Maintenance worker is not running: retention, restore browsing and usage sampling are off."
	var down *Banner
	var unchecked *Banner
	switch v, why, n := judgeProbe(&m.RPC, 1, iv, c.now); v {
	case probeFailing:
		down = &Banner{ID: "C07", Severity: SeverityCritical, Count: m.RPC.ConsecutiveFailures, Text: lead}
	case probeUnchecked:
		b := notChecked("C07b", "Maintenance worker", "a stopped maintenance worker would go unnoticed", why, n)
		unchecked = &b
	}
	if m.Scheduler == nil && unchecked == nil {
		b := notChecked("C07b", "Maintenance worker", "a stopped maintenance worker would go unnoticed",
			"the console does not supply the maintenance scheduler's heartbeat", 0)
		unchecked = &b
	}
	if m.Scheduler != nil {
		stalled, notYet, garbled, last, hasLast := jobVerdict(m.Scheduler, MaintenanceSchedulerStale, startedAt, c.now)
		switch {
		case garbled && unchecked == nil:
			b := notChecked("C07b", "Maintenance worker", "a stopped maintenance worker would go unnoticed",
				"the maintenance scheduler's newest finish"+garbledWhy, 0)
			unchecked = &b
		case stalled && down == nil:
			tail := " The maintenance scheduler has not finished a run since the console started."
			if hasLast {
				tail = " The maintenance scheduler last finished at " + c.clock(last) + "."
			}
			down = &Banner{ID: "C07", Severity: SeverityCritical, At: last, Text: lead + tail}
		case notYet && unchecked == nil:
			unchecked = &Banner{ID: "C07b", Severity: SeverityAlarm,
				Text: "Maintenance worker not checked: the maintenance scheduler has not finished its first run, so a stopped maintenance worker would go unnoticed."}
		}
	}
	if unchecked != nil {
		c.doubt("C07", "") // some part of the worker's health was not judged
	}
	if down != nil {
		return []Banner{*down}
	}
	if unchecked != nil {
		return []Banner{*unchecked}
	}
	return nil
}

// viewBanners is C10: the snapshot is older than two refresh intervals, its age
// is unknown, or the live stream is down.
func viewBanners(v *ViewFacts, loadedAt time.Time, c bannerCtx) []Banner {
	iv := v.RefreshInterval
	if iv <= 0 {
		iv = DefaultRefreshInterval
	}
	if loadedAt.IsZero() || loadedAt.After(c.now.Add(FutureSkewAllowed)) {
		return []Banner{{ID: "C10", Severity: SeverityAlarm, Text: "Live updates disconnected: the age of this data is unknown."}}
	}
	if v.StreamDisconnected || c.now.Sub(loadedAt) > time.Duration(StaleViewIntervals)*iv {
		return []Banner{{ID: "C10", Severity: SeverityAlarm, At: loadedAt.UTC(),
			Text: "Live updates disconnected: data as of " + c.clock(loadedAt) + "."}}
	}
	return nil
}

// databaseBanners is C11, one banner listing every cause; critical when the
// database or its only backup is proven bad, a warning otherwise. Inputs that
// were never measured are causes in their own right.
func databaseBanners(d *DatabaseFacts, c bannerCtx) []Banner {
	var causes []string
	sev := SeverityNone
	add := func(s Severity, cause string) {
		causes = append(causes, cause)
		if s > sev {
			sev = s
		}
	}
	integrityAt, integrityOK := recorded(d.IntegrityCheckedAt, c.now)
	switch {
	case d.IntegrityCheckedAt == 0:
		add(SeverityAlarm, "integrity check has never run")
	case !integrityOK:
		add(SeverityAlarm, "integrity check"+garbledWhy)
	case !d.IntegrityOK:
		add(SeverityCritical, "integrity check failed")
	case c.now.Sub(integrityAt) > IntegrityMaxAge:
		add(SeverityAlarm, "integrity check not run for "+strconv.Itoa(int(c.now.Sub(integrityAt)/(24*time.Hour)))+" days")
	}
	measuredAt, measuredOK := recorded(d.MeasuredAt, c.now)
	switch {
	case d.MeasuredAt == 0 || d.TotalBytes <= 0:
		add(SeverityAlarm, "free disk and WAL size not measured")
	case !measuredOK:
		add(SeverityAlarm, "disk measurement"+garbledWhy)
	case c.now.Sub(measuredAt) > DBMeasureMaxAge:
		add(SeverityAlarm, "free disk and WAL size not measured for "+strconv.Itoa(minutesOf(c.now.Sub(measuredAt)))+" min")
	case d.FreeBytes < 0 || d.FreeBytes > d.TotalBytes || d.WALBytes < 0:
		add(SeverityAlarm, "disk measurement is garbled")
	default:
		if pct := 100 * float64(d.FreeBytes) / float64(d.TotalBytes); pct < DBFreeDiskPct {
			add(SeverityAlarm, "disk below "+strconv.Itoa(DBFreeDiskPct)+"% free ("+strconv.Itoa(int(math.Floor(pct)))+"%)")
		}
		if d.WALBytes > DBWALLimit {
			add(SeverityAlarm, "WAL over 1 GiB")
		}
	}
	switch sb := d.SelfBackup; {
	case sb == nil:
		add(SeverityAlarm, "self-backup not supplied")
	case sb.NotInBuild:
		// db-self-backup is a later milestone (doc.go "Not in this build").
	default:
		last, ok := recorded(sb.LastAt, c.now)
		switch {
		case sb.LastAt == 0:
			add(SeverityAlarm, "no self-backup has been written"+SelfBackupJobWhy(sb.JobClass))
		case !ok:
			add(SeverityAlarm, "self-backup"+garbledWhy)
		case c.now.Sub(last) > DBSelfBackupMaxAge:
			add(SeverityAlarm, "self-backup older than 26 h"+SelfBackupJobWhy(sb.JobClass))
		}
		switch {
		case sb.VerifyFailed:
			add(SeverityCritical, "self-backup verify failed")
		default:
			if s, cause := SelfBackupVerifyCause(sb, c.now); cause != "" {
				add(s, cause)
			}
		}
	}
	since, sinceOK := recorded(d.WorkerStoreFailingSince, c.now)
	var at time.Time // the one clock time in the text, so a page can re-render it
	// The worker's database reads count in memory: with fewer failures than the threshold, or with no
	// clean read since the console started, the critical cause may stand unshown.
	if n := d.WorkerStoreFailures; n != 0 && n < WorkerStoreFailuresToCritical || n == 0 && d.WorkerStoreCheckedAt == 0 {
		c.doubt("C11", "")
	}
	switch n := d.WorkerStoreFailures; {
	case n >= WorkerStoreFailuresToCritical:
		cause := "the maintenance worker cannot read or write the console database"
		if sinceOK {
			cause += " (since " + c.clock(since) + ")"
			at = since
		}
		add(SeverityCritical, cause)
	case n < 0, n == 0 && d.WorkerStoreFailingSince != 0, n > 0 && !sinceOK:
		add(SeverityAlarm, "the maintenance worker's database check is garbled")
	}
	if len(causes) == 0 {
		return nil
	}
	return []Banner{{ID: "C11", Severity: sev, Count: len(causes), At: at,
		Text: "Console database needs attention: " + strings.Join(causes, "; ") + "."}}
}

// SelfBackupJobWhy is the C11 suffix naming why the db-self-backup job's newest run failed: the
// two configuration refusals say which variable to change, any other class is named as it is.
func SelfBackupJobWhy(class string) string {
	switch {
	case class == "":
		return ""
	case class == "not_configured":
		return " (not_configured: CRYO_MAINTAIN_SELF_PREFIX is not set)"
	case class == "no_slot":
		return " (no_slot: CRYO_MAINTAIN_MAX_STREAMS leaves the self-backup no restic slot; keep it at 2)"
	case !classToken(class):
		return " (its latest run failed)"
	}
	return " (latest run: " + class + ")"
}

// SelfBackupVerifyCause is the C11 verify-age cause of sb, the one rule both the C11 banner and the
// System page's "Database self-backup" row read, so the row can never say ok while C11 is critical
// for it. It judges only a self-backup that was written, with a backup time that is usable: with
// none written there is nothing to verify, and a garbled backup time is the backup cause's to
// name (C11 says it). VerifyFailed is the caller's: it is critical at once, whatever the age.
// Severity none and "" when the verdict is fresh or there is nothing to judge.
func SelfBackupVerifyCause(sb *SelfBackupFacts, now time.Time) (Severity, string) {
	if sb.LastAt == 0 {
		return SeverityNone, ""
	}
	if _, ok := recorded(sb.LastAt, now); !ok {
		return SeverityNone, ""
	}
	return selfBackupVerifyAge(sb, now)
}

// selfBackupVerifyAge is the C11 cause of a self-backup that has gone without a verify verdict
// for more than DBSelfBackupVerifyMaxAge: critical, with the age in days and, when a later
// attempt reached no verdict, that attempt's class. The age counts from the newest verdict, or
// from the first backup while there is none (LastAt when the first backup's time is unknown). A
// garbled reference time is an alarm, never quiet. "" when the verdict is fresh.
func selfBackupVerifyAge(sb *SelfBackupFacts, now time.Time) (Severity, string) {
	ref, never := sb.VerifyAt, sb.VerifyAt == 0
	if never {
		ref = sb.FirstBackupAt
		if ref == 0 {
			ref = sb.LastAt
		}
	}
	at, ok := recorded(ref, now)
	if !ok {
		return SeverityAlarm, "self-backup verify" + garbledWhy
	}
	age := now.Sub(at)
	if age <= DBSelfBackupVerifyMaxAge {
		return SeverityNone, ""
	}
	days := strconv.Itoa(int(age / (24 * time.Hour)))
	cause := "self-backup not verified for " + days + " days"
	if never {
		cause = "self-backup never verified in the " + days + " days since the first backup"
	}
	if sb.VerifyAttemptAt > sb.VerifyAt && sb.VerifyAttemptClass != "" {
		if classToken(sb.VerifyAttemptClass) {
			cause += " (latest attempt: " + sb.VerifyAttemptClass + ")"
		} else {
			cause += " (the latest attempt reached no verdict)"
		}
	}
	return SeverityCritical, cause
}

// classToken reports whether s is a path-free class as the worker writes them: 1 to 40 of
// [a-z0-9_]. Anything else is never put into a banner.
func classToken(s string) bool {
	if s == "" || len(s) > 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

// masterKeyBanners is C12: the key is not loaded, or active escrows were
// wrapped under a different key generation.
func masterKeyBanners(m *MasterKeyFacts) []Banner {
	if !m.Loaded {
		return []Banner{{ID: "C12", Severity: SeverityCritical,
			Text: "Master key unavailable: enrollment, escrow reveal and server-side retention are disabled."}}
	}
	mismatched := 0
	for _, id := range m.EscrowKeyIDs {
		if id != m.KeyID {
			mismatched++
		}
	}
	if mismatched > 0 {
		return []Banner{{ID: "C12", Severity: SeverityCritical, Count: mismatched,
			Text: "Master key unavailable: the loaded master key is not the one some escrowed repository keys were wrapped with, so escrow reveal and server-side retention fail for those devices."}}
	}
	return nil
}

// parseLocalTime reads "15:04" (24-hour, as digest_local_time is stored).
func parseLocalTime(s string) (hh, mm int, ok bool) {
	h, m, found := strings.Cut(strings.TrimSpace(s), ":")
	if !found {
		return 0, 0, false
	}
	hh, e1 := strconv.Atoi(h)
	mm, e2 := strconv.Atoi(m)
	if e1 != nil || e2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 || len(m) != 2 {
		return 0, 0, false
	}
	return hh, mm, true
}

// localTimeOn is hh:mm on the local date y-mo-d in loc. A time that a DST
// change skips (02:30 on a spring-forward day) becomes the first instant after
// the gap at the same distance past it (03:30), never an hour early; a time the
// change repeats (01:30 on a fall-back day) is its first occurrence.
func localTimeOn(y int, mo time.Month, d, hh, mm int, loc *time.Location) time.Time {
	t := time.Date(y, mo, d, hh, mm, 0, 0, loc)
	if t.Hour() == hh && t.Minute() == mm {
		return t
	}
	_, offBefore := t.Add(-12 * time.Hour).Zone()
	if later := time.Date(y, mo, d, hh, mm, 0, 0, time.UTC).Add(-time.Duration(offBefore) * time.Second); later.After(t) {
		return later
	}
	return t
}

// digestDueAtOrBefore is the newest instant at or before ref at which the
// digest was due: hh:mm on a local calendar day of loc.
func digestDueAtOrBefore(hh, mm int, loc *time.Location, ref time.Time) time.Time {
	y, mo, d := ref.In(loc).Date()
	due := localTimeOn(y, mo, d, hh, mm, loc)
	if due.After(ref) {
		due = localTimeOn(y, mo, d-1, hh, mm, loc)
	}
	return due
}

// DigestDue returns the newest time at or before now at which the daily digest
// was due, for localTime ("15:04") in loc (nil means UTC); ok is false when
// localTime does not parse. The digest job sends for that due time's local date
// (DigestKey), so triggering it twice on one local day, DST days included,
// names the same digest and sends once (§4.7, §4.8 E05).
func DigestDue(localTime string, loc *time.Location, now time.Time) (time.Time, bool) {
	if loc == nil {
		loc = time.UTC
	}
	hh, mm, ok := parseLocalTime(localTime)
	if !ok {
		return time.Time{}, false
	}
	return digestDueAtOrBefore(hh, mm, loc, now).UTC(), true
}

// DigestKey is the notification_log dedupe key of one recipient's digest for
// the local calendar date of t in loc (nil means UTC):
// "digest:2006-01-02:<rule id>" (§4.7, ADR 0020 decision 8). One row per key, so
// a recipient gets at most one digest per local date, and one recipient can be
// retried without mailing the others twice.
func DigestKey(t time.Time, loc *time.Location, ruleID string) string {
	if loc == nil {
		loc = time.UTC
	}
	return "digest:" + t.In(loc).Format("2006-01-02") + ":" + ruleID
}

// digestNoRecipientID is the warning of a digest that is on, with e-mail set up, and that no
// recipient receives (P20-W2B; the digest's sibling of C18).
const digestNoRecipientID = "C20"

// digestBanners is C14: no digest on the local date of the newest due time
// whose grace has passed. A digest sent earlier that same local date (a manual
// "send now") counts, because the dedupe key is the local date.
//
// A digest that cannot go out for a reason the facts know is a warning that
// says the reason, not a red C14 about a send that was never possible: e-mail
// not set up (C14b) or no recipient with the digest switch (C20).
func digestBanners(d *DigestFacts, c bannerCtx) []Banner {
	if d.NotInBuild || d.Disabled {
		return nil
	}
	if d.NotRead != "" {
		c.doubt("C14", "")
		return []Banner{{ID: "C14b", Severity: SeverityAlarm,
			Text: "Daily digest not checked: " + d.NotRead + ", so a digest that is never sent would go unnoticed."}}
	}
	if d.MailNotSetUp {
		// No relay: nothing can be delivered and nothing is in doubt (as C03b "not set up").
		return []Banner{{ID: "C14b", Severity: SeverityAlarm,
			Text: "Daily digest not sent: e-mail is not set up. Configure the smtp block of config.json, or turn the digest off."}}
	}
	if d.NoRecipient {
		c.doubt("C14", "") // C20 replaces C14: the digest is still not delivered, it is only not judged
		return []Banner{{ID: digestNoRecipientID, Severity: SeverityAlarm,
			Text: "The daily digest has no recipient: it is not mailed to anyone."}}
	}
	hh, mm, ok := parseLocalTime(d.LocalTime)
	if !ok {
		c.doubt("C14", "")
		return []Banner{{ID: "C14b", Severity: SeverityAlarm,
			Text: "Daily digest not checked: digest_local_time is not set, so a digest that is never sent would go unnoticed."}}
	}
	due := digestDueAtOrBefore(hh, mm, c.loc, c.now.Add(-DigestGrace))
	ld := due.In(c.loc)
	y, mo, day := ld.Date()
	dayStart := time.Date(y, mo, day, 0, 0, 0, 0, c.loc)
	sent, sentOK := recorded(d.LastSentAt, c.now)
	if d.LastSentAt != 0 && !sentOK {
		c.doubt("C14", "")
		return []Banner{{ID: "C14b", Severity: SeverityAlarm,
			Text: "Daily digest not checked: the newest digest send" + garbledWhy + ", so a digest that is never sent would go unnoticed."}}
	}
	if sentOK && !sent.Before(dayStart) {
		return nil
	}
	by := due.Add(DigestGrace)
	return []Banner{{ID: "C14", Severity: SeverityCritical, At: by.UTC(),
		Text: "Daily digest was not delivered. It was due by " + c.clock(by) + "."}}
}

// growthPerDay is the least-squares usage growth in bytes per day over the
// valid samples; ok is false with fewer than two valid samples or a span under
// an hour (too little to project from).
func growthPerDay(samples []UsageSample, now time.Time) (float64, bool) {
	type pt struct{ x, y float64 }
	var pts []pt
	for _, s := range samples {
		if t, ok := recorded(s.At, now); ok {
			pts = append(pts, pt{float64(t.UnixMilli()) / float64(24*time.Hour/time.Millisecond), float64(s.Bytes)})
		}
	}
	if len(pts) < 2 {
		return 0, false
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].x < pts[j].x })
	if (pts[len(pts)-1].x-pts[0].x)*24 < 1 {
		return 0, false
	}
	var mx, my float64
	for _, p := range pts {
		mx += p.x
		my += p.y
	}
	mx /= float64(len(pts))
	my /= float64(len(pts))
	var num, den float64
	for _, p := range pts {
		num += (p.x - mx) * (p.y - my)
		den += (p.x - mx) * (p.x - mx)
	}
	if den == 0 {
		return 0, false
	}
	return num / den, true
}

// quotaBanners is C15 for the worst storage target with a soft quota: 80 %
// warns, 90 % and 100 % are critical, and a growth projection that reaches
// 100 % within 14 days is critical. A target with a quota whose usage was never
// measured, whose measurement time is garbled or in the future, or whose usage
// is older than QuotaMeasureMaxAge is C15b.
func quotaBanners(q *QuotaFacts, c bannerCtx) []Banner {
	if q.NotInBuild {
		return nil
	}
	var worst *Banner
	worstPct := -1.0
	unmeasured := 0
	unmeasuredName, unmeasuredWhy := "", ""
	withQuota := 0
	for i := range q.Targets {
		t := &q.Targets[i]
		if t.SoftQuotaBytes <= 0 {
			continue // no quota set: nothing to measure against
		}
		withQuota++
		at, ok := recorded(t.MeasuredAt, c.now)
		why := ""
		switch {
		case t.MeasuredAt == 0:
			why = "usage has never been measured"
		case !ok:
			why = "the newest usage measurement" + garbledWhy
		case t.UsedBytes < 0:
			why = "the newest usage figure is garbled"
		case c.now.Sub(at) > QuotaMeasureMaxAge:
			why = "usage has not been measured for " + strconv.Itoa(int(c.now.Sub(at)/time.Hour)) + " h"
		}
		if why != "" {
			unmeasured++
			if unmeasured == 1 {
				unmeasuredName, unmeasuredWhy = t.Name, why
			}
			continue
		}
		pct := 100 * float64(t.UsedBytes) / float64(t.SoftQuotaBytes)
		sev := SeverityNone
		switch {
		case pct >= QuotaCritPct:
			sev = SeverityCritical
		case pct >= QuotaWarnPct:
			sev = SeverityAlarm
		}
		projection := ""
		if pct < 100 {
			if g, ok := growthPerDay(t.Samples, c.now); ok && g > 0 {
				days := float64(t.SoftQuotaBytes-t.UsedBytes) / g
				if days < QuotaProjectionDays {
					sev = SeverityCritical
					switch n := int(math.Floor(days)); n {
					case 0:
						projection = " Projected full in less than a day."
					case 1:
						projection = " Projected full in about 1 day."
					default:
						projection = " Projected full in about " + strconv.Itoa(n) + " days."
					}
				}
			}
		}
		if sev == SeverityNone {
			continue
		}
		if worst != nil && (sev < worst.Severity || (sev == worst.Severity && pct <= worstPct)) {
			continue
		}
		shown := int(math.Floor(pct))
		on := ""
		if t.Name != "" {
			on = " on " + t.Name
		}
		worst = &Banner{ID: "C15", Severity: sev, Count: shown,
			Text: "Storage at " + strconv.Itoa(shown) + "% of quota" + on + "." + projection}
		worstPct = pct
	}
	var out []Banner
	if worst != nil {
		out = append(out, *worst)
	}
	if missing := q.WithQuota - withQuota; missing > 0 && unmeasured == 0 {
		// Targets with a quota whose usage the loader did not supply: never "within quota".
		c.doubt("C15", "")
		return append(out, Banner{ID: "C15b", Severity: SeverityAlarm, Count: missing,
			Text: "Storage usage not checked: " + strconv.Itoa(missing) + " of " + strconv.Itoa(q.WithQuota) +
				" targets with a quota have no usage figure, so a full quota would go unnoticed."})
	} else if missing > 0 {
		unmeasured += missing
	}
	if unmeasured > 0 {
		c.doubt("C15", "")
		subject := "Storage usage"
		if unmeasuredName != "" {
			subject += " of " + unmeasuredName
		}
		if unmeasured > 1 {
			subject += " and " + strconv.Itoa(unmeasured-1) + " more targets"
		}
		out = append(out, Banner{ID: "C15b", Severity: SeverityAlarm, Count: unmeasured,
			Text: subject + " not checked: " + unmeasuredWhy + ", so a full quota would go unnoticed."})
	}
	return out
}

// loginFileConsequence is what a C17b warning says goes unwatched.
const loginFileConsequence = "a retired login left in the gateway file would go unnoticed"

// loginFileBanners is C17: the newest clean read of the gateway's login file found a retired device's
// login, so the gateway still accepts it. It stands until a clean read finds none, whatever happened in
// between. C17b: there are retired devices and the file cannot be judged, because it cannot be read,
// has not been read lately, or a retired device's record is unusable. None of that ever reads as removed.
func loginFileBanners(f *LoginFileFacts, iv time.Duration, c bannerCtx) []Banner {
	if f.InFile > 0 {
		return []Banner{{ID: "C17", Severity: SeverityCritical, Count: f.InFile,
			Text: "The gateway login of a retired device is still in the gateway file: the gateway may still accept it until the sync succeeds."}}
	}
	unchecked := func(why string, n int) []Banner {
		c.doubt("C17", "") // a retired device's login may still be in the file
		return []Banner{notChecked("C17b", "Gateway login removal", loginFileConsequence, why, n)}
	}
	switch {
	case f.NotRead != "":
		return unchecked(f.NotRead, 0)
	case f.Retired < 0 || f.RetiredGarbled < 0:
		return unchecked("the count of retired devices is garbled", 0)
	case f.RetiredGarbled > 0:
		return unchecked("a retired device has an unusable retire time", f.RetiredGarbled)
	case f.Retired == 0:
		return nil
	case f.MeasuredAt == 0:
		return unchecked("the gateway file has not been read yet", 0)
	}
	at, ok := recorded(f.MeasuredAt, c.now)
	if !ok {
		return unchecked("the newest read of the gateway file"+garbledWhy, 0)
	}
	if f.ReadFailed != "" {
		return unchecked("the gateway file cannot be read ("+f.ReadFailed+")", 0)
	}
	if f.Interval > 0 {
		iv = f.Interval
	}
	if age := c.now.Sub(at); age > time.Duration(ProbeStaleIntervals)*iv {
		n := minutesOf(age)
		return unchecked("the gateway file has not been read for "+strconv.Itoa(n)+" min", n)
	}
	return nil
}
