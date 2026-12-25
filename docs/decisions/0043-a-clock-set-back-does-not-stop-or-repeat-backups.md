# ADR 0043 - A clock set back does not stop or repeat backups

**Date:** 2026-12-25 - **Status:** Accepted (the operator approved the fix on 2026-12-25) - **Decider:** the operator

## Context

The agent works out from its journal whether a backup is due, and took the run with the latest start time for the newest one. A PC
whose clock is wrong (a flat CMOS battery, a wrong date typed in) journals a run in the future. Once the clock is right again that
run stays "the newest" until the clock passes it:

| The run dated in the future | Schedule | What happened until the clock passed it |
|---|---|---|
| succeeded | interval | one backup after the other: 28 in 10 seconds, measured with a fake restic |
| failed | any | no scheduled backup: its retry wait counted from the future |
| succeeded | fixed time | no scheduled backup: the slot counted as attempted |

The waits kept in memory did the same: an agent that started, was turned away by the fleet cap or was waiting out its jitter while the
clock was ahead started nothing until the clock got there again. The upload of a result that had failed once waited as long.

A clock set back while a backup ran gave a record that ends before it starts. The console refuses such a record for good, so a good
backup was never reported.

## Decision

1. **The newest run is the one written last**, not the one with the latest start time (`journal.RecentRuns`).
2. **A time more than 5 minutes ahead of the clock is not believed**; less is a time sync, and the run counts as it is. A last success
   ahead makes a backup due at once, as before; an attempt that
   started ahead does not mark a slot as attempted; a wait (retry, startup delay, start lease, jitter) that began ahead is over, and so is an upload
   retry more than 65 minutes away.
3. Together: after the correction the device makes one backup if the schedule allows one, and that run, written last, is what the
   schedule and the retry wait count from.
4. **A backup never ends before it starts**: when the clock was set back meanwhile, its end is its start.

`cryo-agent status` uses the same rules.

## Consequences

- With a fixed time, a clock set back by more than 5 minutes shortly after the slot gives up to two extra backups: one at once, for
  the slot of the day before, and one when the clock reaches the slot again. They are small incremental runs.
- A lost result whose open row is damaged too is written again as a new row, after newer runs (ADR 0042). It then counts as the
  newest: a needless retry, or a retry that waits for the next slot. It needs a damaged journal, which has its own alarm.
- The run list shows each run with the time its clock had. The console corrects the times it stores by the device's clock offset
  and never keeps one later than their arrival, as before, so nothing changes there.
- The journal hold and the gateway watchdog measure with the monotonic clock and were not affected.
- An upload retry that was set less than 65 minutes ahead still waits that long. The result comes late; nothing is lost.
- A self-update that was cut off (a power cut during the install, say) holds the backups until its hand-off is given up, 45 minutes
  after it began. A hand-off from a clock that was ahead gets those 45 minutes from when the agent first sees it so, and a rollback its
  guard left unfinished its 2 hours and 10 minutes. A restart starts that time again, and a clock that was only a little ahead adds
  what it was ahead: at worst about twice the time.
- The other waits of the self-update are not covered. The retry of a failed update comes late by as much as the clock was ahead. A
  rollback that waits for a restart is reported only after a restart later than the time in its record, and new updates wait for it.
  The guard's rollback of a new version that never checks in comes late too, and that one matters: if the new version cannot run at all, nothing backs up until then. It takes a broken release
  and a wrong clock during its install.
