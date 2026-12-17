# ADR 0037 - Critical console conditions are mailed, and the heartbeat ping covers mail itself

**Date:** 2026-12-16 - **Status:** Accepted (operator, 2026-12-16) - **Decider:** the operator

This ADR extends [ADR 0020](0020-m4-alerting-and-the-daily-digest.md) decision 4 (what is mailed at once), decision 6 (what an
alarm episode can belong to) and decision 12 (when the heartbeat ping is withheld). ADR 0020 is not edited, and every other
ruling in it stands.

## Context

ADR 0020 mails when a **device** or a **customer** becomes critical. A condition of the console itself (a banner: the gateway is
unreachable, the maintenance worker is down) is shown on every page and in the next daily digest, and is never mailed when it
starts. The pilot's outage tests on 2026-12-16 showed what that means (`docs/lab/p22-acceptance.md`, exit criteria): the gateway
was stopped, the board said "no agent can back up", and no message went out. Devices turn STALE only after their SLA time, and
the digest goes out once a day and lists only what is still wrong at that moment, so an outage at 8:00 could stay unmailed for
most of a day. Pilot exit criterion 1 asks for a mail about every outage.

A mail outage is the special case: it cannot be mailed.

## Decision

1. **A critical banner opens an alarm episode of a new subject, `console`,** and is mailed through the existing batches: one
   message per evaluator pass, the same delivery rows, retries, and one recovery notice when it ends. Device, customer and console
   alarms of one pass share one message. Warning-level banners stay on the board and in the digest.
2. **Mail waits two minutes.** The episode opens at once; its alert is due when it has been open for two minutes and the
   console still shows the condition as critical in that pass. One that ends sooner is never mailed and owes no recovery notice
   (ADR 0020 decision 6 already says so). This keeps the restart of an upgrade, and a single failed probe of the worker, out of
   the mailbox. The two minutes start when the banner appears, after the probe's own threshold: an alert goes out about
   5 minutes after the gateway stops and about 3 minutes after the worker does.
3. **An alarm ends on evidence, never on the lack of it.** An open console episode closes only when the newest check of its
   condition passed. The code that raises the banners also reports which conditions it cannot rule out (`FleetView.InDoubt`): a
   check that has not run since the console started, that did not complete, or whose newest run failed without reaching the
   threshold of its banner; and a condition that another one hides (an unreachable gateway hides the gateway's certificate). An
   episode stays open while its condition is shown at any severity or is in doubt. No timer is involved, so the rule holds for
   every probe interval and for a console that crashed. A doubt is not shown on the board: it opens nothing and mails nothing.
4. **Two critical banners open an episode and are never mailed:** C03 (alert e-mail cannot be delivered), because the message
   would go through the relay that fails and each failed attempt would feed the same banner; and C06 (alerting is stalled),
   because the job that would mail it is the one that stalled. Both are the outside monitor's to report.
5. **The heartbeat ping is withheld while C03 has stood for two minutes** (class `mail_failing`), as it already is while the
   evaluator is not healthy. The outside monitor then reports the missing ping. For C03 the newest message
   decides. Once sends have failed, a passing connection check is not enough: C03 ends with the next message the relay accepts for a
   configured recipient. A test mail to a recipient's address counts, so after a long mail outage it ends C03 sooner than the next
   digest. A test to any other address does not: it would hide a recipient whose mail is still refused. A test mail the relay
   refuses raises C03 too. A message accepted for a recipient clears that; a test accepted for another address clears it only when
   the refused test was not to a recipient either. Without a configured relay C03 is not raised, whatever failed before. Without a configured ping URL, or with a
   monitor that sends its own alerts through the same relay, a mail outage is visible on the board only.
6. **A console alarm cannot be acknowledged or snoozed** in this version. It is mailed once while it lasts.
7. **A critical banner this code does not know is mailed** under its own text. Silence is the wrong default.

Schema 9 rebuilds `alarm_episodes` to accept the new subject (`0009_console_episodes.sql`); existing rows are copied unchanged.

## Rejected

- **A separate table and sender for console conditions.** It would copy the batch, retry and recovery rules, which took several
  reviews to get right.
- **Mailing at once, without the two minutes.** Each upgrade stops the worker for some seconds, and the first failed probe is
  already critical. Mail that arrives on every upgrade is mail nobody reads.
- **Keeping alarms open for a fixed time after a start.** The first version did. The time has to cover the probe interval, the
  threshold and the probe lease a crashed process leaves behind, and with default settings five minutes did not: a crash during a
  gateway outage could mail "resolved" with the gateway still down.
- **A "failure" call to the outside monitor.** It is a feature of one vendor. A missing ping works with all of them.

## Consequences

- A customer outage that starts with the gateway now produces one early message about the gateway, and later the devices' own.
- A condition that comes and goes slower than every two minutes mails an alert and a recovery each time.
- An alert whose send and three retries all fail (about 20 minutes) is not sent again when the relay returns, as for device alarms
  (ADR 0020 decision 9). C03 then stands, so the ping stays withheld and the outside monitor calls.
- The gateway banner has a second source: in a fleet of five devices or more, half of them report that they cannot reach the gateway.
  An alarm raised by them alone, while the console's own check of the gateway passes, can end because too few of them still
  report. Holding it would keep a gateway alarm open forever on a small fleet. Devices that go silent raise their own alarms.
- While the outside monitor is alarming about mail, it cannot also report that the console died. The operator is already called.
- Going back to a console with schema 8 needs the database copy `cryo-upgrade.sh` made.
