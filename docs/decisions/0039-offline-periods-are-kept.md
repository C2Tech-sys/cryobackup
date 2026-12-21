# ADR 0039 - The console keeps the times it did not hear from a device

**Date:** 2026-12-21 - **Status:** Accepted (operator, 2026-12-21) - **Decider:** the operator

## Context

Pilot exit criterion 2 (`docs/lab/p22-acceptance.md`) asks for 95 % of the scheduled runs inside the policy's SLA over 45 days, with
the time a device was off left out, "from the console's own heartbeat record". That record does not reach back that far: the
`heartbeats` table is a ring of 24 hours (setting `heartbeat_ring_hours`, at most 168), and `device_presence` holds the newest
heartbeat only. A PC that was off over a weekend and missed three runs looks, on Tuesday, exactly like one that was on and failed
to back up. The old rows survive only in old self-backup copies.

## Decision

1. **A new table, `offline_periods`, gets one row for each silence of ten minutes or more:** the device, the last heartbeat before the
   silence and the first one after it, in server time.
2. **The heartbeat that ends the silence writes the row,** in its own transaction. There is no job and no timer. A device that is silent
   now has no row yet; `device_presence.received_at` says since when.
3. **Ten minutes, not a setting.** A running agent that can reach the console is heard every 60 seconds, and at the latest 6 minutes
   10 seconds after an outage ends (retry backoff at most 5 minutes, ADR 0018). A test holds the limit above that. Two agents may
   be slower and leave a period although they run: one the console told to wait (`Retry-After`, honoured up to an hour), and one
   whose token was refused, which asks about once an hour until it is accepted again.
4. **The row says "not heard", not "off".** Three facts that would otherwise be lost are kept with it, because they tell the cases apart:
   - `agent_uptime_s`, from the heartbeat that ended the silence. At least as long as the silence: the agent process lived
     through it, so the PC slept, hibernated or was shut down with Windows Fast Startup (which hibernates the services), or
     it had no way to the console. Shorter: the agent started during it, so the PC was shut down fully or restarted, or the
     agent service was stopped. The row cannot tell these two apart; the PC's own event log can.
   - `clock_shift_ms`, how far the device's clock and the server's moved against each other between the two heartbeats. The
     length of the silence plus this is its length by the device's own clock. When the two lengths differ, one of the clocks was
     changed. The same difference on every device heard at that moment: the server's, and the device's length is the true one
     (about a minute: nobody was silent). On one device only: its own, and the server's length is the true one.
   - `console_started_at`, when this console process started inside the period. The silence may then be the console's own, and a
     reader must not take it for the device's without looking.
5. **Rows are kept until the device is purged.** They hold times and durations: no name, no address, no path.

Schema 10 adds the table (`0010_offline_periods.sql`) and changes nothing else.

## Consequences

- The record starts with the upgrade. Periods from before it are not made up.
- A server clock that steps ahead by ten minutes or more, also when it is put right after it was set back, leaves a row on every
  device heard at that moment, and makes a silence it falls into longer by the step; `clock_shift_ms` shows both. A silence
  during which the server's clock was set back is recorded shorter by that much, or not at all when less than ten minutes
  remain.
- A console that is down for less than ten minutes can leave periods too, because the agents come back up to six minutes later.
  They carry `console_started_at`.
- A console that hung, or lost its network, without being restarted leaves a period on every device at about the same time and no
  `console_started_at`. A reader who sees that has the answer.
- With a single device the row alone cannot say whose clock was changed (a PC with a dead clock battery, a virtual machine that
  was paused). The console host's time-sync log can.
- Nothing shows the table in the interface yet. The tally of criterion 2 reads it with the query in `docs/lab/p22-acceptance.md`.
- Alarms do not read it. MISSED, STALE and UNSEEN work as before.

## Rejected

- **A longer heartbeat ring.** It is one row a minute for each device, 65 000 for 45 days, to answer a question that needs a handful.
- **Leaving the console's own downtime out of the period.** The time the console was down is only known to about a minute, and a
  corrected number hides that it was corrected. The flag leaves the judgement to the reader.
- **Dropping the rows that a moved clock causes.** Both clocks can be wrong, and a rule that drops false rows can drop a real one: a
  first version measured the silence from the newest heartbeat of the ring and lost real silences after the clock had run ahead.
  A false row can be recognised, a missing one cannot.
- **A job that looks for silent devices.** It would record the same periods later, and miss those that begin and end while the console
  is down.
