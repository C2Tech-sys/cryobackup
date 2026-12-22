# ADR 0040 - The daily digest names a device that missed a scheduled run

**Date:** 2026-12-21 - **Status:** Accepted (the operator asked for the fix on 2026-12-21; the placement below is open to their review) - **Decider:** the operator

## Context

The daily digest ([ADR 0020](0020-m4-alert-mail-and-digest.md), decision 8) lists the exceptions that §5.7 of the design names:
MISSING customers, then UNKNOWN, unseen, blank, failed, stale, partial, escrow, maintenance, parked, and deferred for more than a
day. MISSED, "a scheduled run did not happen", is not on that list: it is an early warning that does not alarm (§4.2) and turns
into STALE when the device stays quiet. But the digest's headline counts every device by its state, MISSED included.

The pilot's sleep test showed the result. The digest of Sun 20 Dec 2026 said "2 of 3 devices backed up. 1 missed a scheduled run."
and then named no device: Warnings read "None", the Attention tile read 0, and the tiles did not add up to the Devices tile. A
reader had to open the console to learn which PC it was, which is what a digest is meant to save.

## Decision

1. **A device whose primary state is MISSED is listed in the digest.** `state.DigestOf` gives it its own kind, `missed`, ranked
   after maintenance and before the parked devices. An OUTDATED agent whose alarm is switched on still comes last, as before.
2. **It is listed under Warnings.** It is the one exception the headline names among the devices that should have backed up and
   did not, so it sits with the warnings, not with the parked and long-deferred devices. It counts in the Warnings number of the
   totals line and in the Attention tile.
3. **The line says when the device last backed up.** A MISSED line's "since" is when the device became MISSED (the run's due
   time plus the allowed slack); the line adds "last backup" and the device's last success, which is what the reader needs to
   judge it. When the engine does not know a last success, the line says "an unknown time" rather than leaving it out.
4. **It still does not alarm.** No mail of its own, as before. A missed run alone does not make the day "Not all clear": the
   headline and the subject keep their words ("2 of 3 devices backed up, 1 missed a scheduled run"). A MISSED device that also
   carries an alarm-level flag is listed once, in the band of that alarm, and makes the day not all clear as that alarm always did.
   On a day that is not all clear for another reason, the headline and the subject count the MISSED line among the warnings, as
   the Warnings section does: a failed device and a missed run read "1 critical, 1 warning", where they read "1 critical, 0
   warnings" before.
5. **A device left out of the digest by its policy is still only counted**, as every excluded device is.

## Consequences

- One code path changes: `state.DigestOf` and the digest renderer (`internal/console/notify/digest_m4.go` and its two templates).
  No schema change, no setting, no change to the board, the alert mail or the engine's states.
- A fleet with many devices in MISSED, for example after a long weekend with PCs off, gets a longer Warnings section. That is
  the point: each one is a run that did not happen.
- Other states that the headline counts but the digest does not list (PENDING_FIRST, DEFERRED for less than a day, an OUTDATED
  agent that does not alarm) are unchanged. They are not runs that were due and did not happen, and the tiles still need not add
  up when such a device is present.
