# ADR 0042 - A device that cannot back up says so

**Date:** 2026-12-24 - **Status:** Accepted (the operator approved the design on 2026-12-24) - **Decider:** the operator

## Context

The agent stores no "next run". At every look at the schedule it works out from the backup rows of its journal whether a backup is
due. When the journal failed, both directions went wrong, measured in the 10 seconds after one look at the schedule, with a good
backup just made (the last row: with a backup due):

| Journal | Backups started | Run records that reached the console |
|---|---|---|
| works | 0 | 0 |
| the rows cannot be read | 13 | 12, all successes |
| a run's row cannot be written | 71 | 0 |

A failed read was taken for "no rows": never backed up, due now, first attempt. A row that could not be written left the backup as
due as it was, and the end of each attempt asks for the next look at once. The console did not see either: in the first case it saw
a device with fresh backups, in the second a device that turned MISSED (no alarm) and, days later, STALE.

Three other faults on the device stop every backup and were just as quiet on the console: a state directory whose owner or DACL
changed, a restic binary that fails its verification, and a device without a repository key.

## Decision

**The agent**

1. **An error is never read as "no runs".** Without facts no scheduled backup is planned, and a run whose facts cannot be read again
   when it starts does not start: it asks for no start lease and writes no record.
2. **The journal hold.** While the journal fails, scheduled starts (schedule, catch-up, retry, boot, wake) wait. The hold is in
   memory: the journal is what cannot be used.
   - After a failed **read** they wait until a read works. The scheduler and the heartbeat each read about once a minute.
   - After a **start that came to nothing** they wait 1 minute, doubling to 30: the run's row could not be written, or its facts
     could not be read although the plan's could. Only a real start can show that the journal takes a run again, so one is tried
     after each wait. A row that is written ends the hold; a good read does not, or reads that fail now and then would start run
     after run.
   - After a backup whose **result** could not be stored, the agent keeps the result in memory and tries to store it again after the
     same waits, without making a backup. Until then no scheduled backup starts: the journal shows that run without an end, so most
     schedules would make it again (a fixed time or a schedule without catch-up would wait for its next slot, and nobody would hear
     of the loss until then). Only storing it, or the result of a newer backup, ends this hold. The service stop tries once more; if
     that fails too, or the power goes first, the next start closes the run as interrupted or abandoned, as before
     ([ADR 0038](0038-an-interrupted-backup-is-an-event-log-warning.md)).
   - A read that the service stop cancelled counts as nothing.
3. **Back up now is not held.** It is tried once per press, also while the journal fails: it is the way to get one more backup off a
   disk that is dying. It needs its command and its run in the journal, so on a journal that takes no write at all it does not run.
   When only the command's result cannot be stored, the console's second delivery of the command does not run it again.
4. **The agent does not update itself while a hold runs or the alarm of point 5 is on.** An agent restarted on a damaged journal
   refuses to start, and so does the old version a rollback brings back. The update waits with the existing reason `before_backup`.
   A single failure whose wait is over does not stop it: when nothing is due, or the device is paused, no backup would ever show
   that the journal works.
5. **Event Log 1014, error**, at the second failure in a row, once per episode, without a path. `agent.log` gets an information line
   when the episode ends. One failure alone is not an alarm. After a lost result the second failure, or its end, comes within about a
   minute.
6. **The heartbeat says why every scheduled backup is held**, in the optional field `backups_blocked`: `state_dir`, `repo_key`,
   `restic` or `journal`, the first that applies in this order. `journal` is sent from the moment of the 1014 until the episode ends,
   and either change sends a heartbeat at once. `cryo-agent check-in`, a process of its own, cannot see the service's hold: it reads
   the journal and makes the writes of a run in a transaction that leaves nothing, and says `journal` when either fails. It writes
   no event.

**The console**

7. **A non-empty `backups_blocked` is FAILED, critical, reason `agent_blocked`,** with a text per value and a generic one for a value
   it does not know. It holds also when the newest run succeeded. It clears with the first heartbeat without the field.
8. **It is suppressed as FAILED is** (a retired or paused device), with one difference: like a hard failure it also ends
   PENDING_FIRST, because a new device that cannot back up will not get past its first backup by waiting.
9. **The device page and the digest name the reason** and what to do on the device.

## Consequences

- The console is upgraded before the agents, as always: it stores the value in a new column (migration 0012). An older agent never
  sends the field and nothing changes for it.
- An alarm over rows that could not be written ends only with one that is. If nothing is due (the failures were two presses of Back
  up now), the device stays FAILED, and takes no update, until its next scheduled backup, or until Back up now is pressed again
  after the repair. An alarm over a lost result ends by itself within 30 minutes of the repair.
- `cryo-agent status` shows no planned start while the backups are held. It reads the plan from the journal: a plan that the agent
  could not delete there is ignored once its time has passed.
- A check-in reports what it finds itself. When a fault comes and goes it can find the journal working while the service still holds,
  and its one heartbeat then goes out without `journal`; the service's next one, within about a minute, says it again.
- Not decided here: repairing or replacing a damaged journal, and the refusal to start on one, which the console still sees only as
  a device that went silent (UNSEEN).
- The message table, the id list and the documentation table change together (`deploy/windows/README.md`).
