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

## Decision

1. **The newest run is the one written last**, not the one with the latest start time (`journal.RecentRuns`).
2. **A time later than now is not believed.** A last success in the future makes a backup due at once, as before; an attempt that
   started in the future does not mark a slot as attempted; a retry wait counted from a finish in the future is over.
3. Together: after the correction the device makes one backup if the schedule allows one, and that run, written last, is what the
   schedule and the retry wait count from.

`cryo-agent status` uses the same rules.

## Consequences

- A clock that steps back a second right after a backup can still cause one extra backup. It costs one small incremental run.
- The run list shows each run with the time its clock had. The console corrects the times it stores by the device's clock offset
  and never keeps one later than their arrival, as before, so nothing changes there.
- Waits kept in memory (the start lease, the journal hold, the jitter) are measured with the monotonic clock and were not affected.
