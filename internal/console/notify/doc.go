// Package notify turns alarm episodes into operator mail (ADR 0020 decisions 4 to 10): the alert
// and recovery messages, the daily digest, the dispatcher that owns one delivery end to end, the
// alerting step of every alarm-evaluator pass (Notifier), the daily-digest job's work, send-now and
// preview (Digester; its doc says how one digest per local date per recipient is kept) and the
// notification-retry job's work (Retrier).
//
// # What a message says
//
// A message is rendered from the state view (state.FleetView) and the episodes of its batch,
// nothing else: customer names, host names, state words, times in the operator's display zone,
// error class words and the console's URL. Never a path, a file name, file contents, a note, a
// pause reason or a policy name: none of those is read here. Bodies are multipart text and HTML
// with inline styles only, no remote content, no image and no link that changes state.
//
// # One message per pass
//
// Everything that became critical in a pass goes to each recipient with the alerts switch as one
// message, grouped by customer (decision 5). Alarm-level states (PARTIAL, MAINT_FAILED,
// ESCROW_UNVERIFIED, OUTDATED) open episodes, so an operator can acknowledge them, but are never
// mailed here: they belong to the digest. An acknowledged alarm, or one of a suspended customer
// (DH10), is held back while that lasts; a snooze that ends while the alarm persists raises it
// again (store.RearmLapsedSnoozes).
//
// # A short gap in blocked backups (ADR 0042)
//
// A device is FAILED while its agent says it starts no scheduled backup, and no longer with the
// first heartbeat without that; one that never backed up is BLANK too, and reads PENDING_FIRST again
// while its grace runs. The open episodes the block raised are held for blockedClearHold after that
// heartbeat (heldByGap), so a field that comes and goes is one alarm, with one acknowledgement. A
// held episode is neither mailed nor re-armed; it closes, with its one recovery, when the time is up.
// A first backup releases the hold. The digest lists a held alarm as a warning (addHeld), so a day
// with an open alarm is never "all clear".
//
// # The console's own conditions (ADR 0037)
//
// A critical banner of the console (the gateway is unreachable, the worker is down) opens an
// episode of the subject "console", whose alarm type is the banner id ("C05.gateway" for the
// certificate of the gateway). It is mailed in the same batch once it has been open for
// ConsoleMailAfter, as a first group named "Console", and one recovery notice follows. C03 and C06
// open an episode and are never mailed (the relay that fails, the job that stalled); the heartbeat
// ping, withheld while C03 stands, is how the outside monitor hears of them. Not knowing is no
// recovery: an open console episode closes only when the newest check of its condition passed, which
// is what keepOpen asks of the view: it shows no banner of the condition at any severity, and
// FleetView.InDoubt does not list it (the code that raises the banners lists the conditions it cannot
// rule out: a check that has not run since the console started, that failed fewer times than its
// banner needs, or that another condition hides). No timer is involved. A doubt is never shown, opens
// no episode and mails nothing. A critical banner whose id does not fit the alarm type's shape is
// mailed under a made-safe type (ConsoleAlarmType). A console alarm cannot be acknowledged or snoozed,
// and a suspended customer does not mute it.
//
// A recovery notice follows only an alert that reached someone: an episode closes owing one when a
// delivery row of its alert batch was sent. When every row of the batch failed for good or was
// suppressed, the recovery is settled without a message; while a row is still in retry, it waits.
//
// A retried alert is the original notification, delayed: it carries every episode of its batch
// that is still open, whether or not it has been acknowledged, snoozed or its customer suspended
// since (the mute rules apply when a batch is formed, never to a retry). Closing is the only reason
// an episode is left out of a retry, and its recovery is then settled without a message, unless
// another row of the batch is sent, or queued and never attempted (it may still carry the episode).
//
// One residual class is accepted: if an alarm closes while its alert is still undelivered to every
// recipient, and at least one of those rows is still queued and has never been attempted, each
// recipient with the recoveries switch can receive a resolved notice for an alarm nobody was
// mailed. Three ways in are known: a send held in flight that then fails, a restart between the
// pass's mark and its send, and a row deferred by the pass's send budget. It is a spurious
// "resolved", never a lost alert; every narrower rule tried lost alerts, and telling these cases
// apart would need the delivery log to record which episodes each message carried.
//
// # Batches and crash safety
//
// A batch is the episodes one pass mails together. Its id is the time the pass marks them
// notified, in epoch milliseconds, and every delivery row of the batch carries it in its dedupe
// key: "alert:<ms>:<rule id>" (recovery notices: "recovery:<ms>:<rule id>"). A pass writes in
// this order:
//
//  1. one delivery row per recipient (store.EnqueueDelivery, result queued);
//  2. the episodes marked notified at the batch id (store.MarkEpisodesNotified, one transaction);
//  3. the sends, each followed by its mark on the delivery row.
//
// A crash between 1 and 2 leaves queued rows whose batch id no episode carries. The next pass
// mails the still unnotified episodes under a new batch id, and the retry job, which re-renders
// a row from the episodes of its batch id, finds none for the orphaned rows and suppresses them
// (reason deduped): nothing is mailed twice and nothing is lost. A crash between 2 and 3 leaves
// marked episodes and queued rows; the retry job picks those rows up once they are
// store.QueuedStaleAfter old and sends them. From step 2 on the delivery row owns the message.
//
// A pass sends only rows it created. Two passes that overlap both write rows, but only one marks
// the episodes: the other's mark changes nothing, so it suppresses its rows and sends nothing. A
// batch id that already has a row (another process used that millisecond) is never reused: the
// pass suppresses what it wrote under it and takes the next millisecond, five tries at most.
//
// # Failing loudly
//
// Mail trouble never fails or stalls an evaluator pass: every send has its own deadline and its
// outcome ends in the delivery log, which feeds banner C03. A store error does fail the pass:
// alerting that cannot read its own state is stalled alerting (C06), never a quiet green.
// Log lines carry ids, kinds, counts and class words only.
package notify
