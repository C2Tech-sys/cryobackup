# Runbook: device retention (forget, prune, check)

The maintenance worker keeps each device repository to its policy's retention
([ADR 0034](../decisions/0034-device-retention-runs-before-the-pilot.md)). It runs beside the scheduler pass, at most three
devices a step, one operation at a time: `forget --dry-run`, a safety guard, the real `forget`, then `prune` and `check` when they
are due. Defaults: forget every 7 days, prune and check every 30 (`maintenance.*_every_days` in the policy).

## Where to look

- **Device page, run history:** one row per operation, kind `forget`, `prune`, `check` or `unlock`, trigger `schedule`. A
  forget's counts say how many snapshots it saw, how many the dry run listed for removal and how many were removed.
- **RETENTION FAILED** (MAINT_FAILED) on the device: a forget, prune or check failed or was refused, or no forget succeeded for
  twice the forget cadence (`forget overdue`). The reason popover names which.
- **Worker log** (`journalctl -u cryo-maintain`): `device retention step finished` with counts after each step that had work,
  `restic run finished` per run (kind, exit code, outcome, `elapsed_ms`), and `forget refused by the safety guard` with the
  reason in the `guard` field. No path and no restic text are logged. The step line's `ineligible` counts devices that stopped
  being maintainable while the step ran (retired and similar: nothing ran, not a failure); `no_room` counts operations deferred so
  that one restic slot stays free for browse and the rest (not a failure; due again in 15 to 60 minutes).

Not maintained, by design, and never shown as forget overdue: retired and purging devices (their archive stays restorable),
customer-held keys (the escrow panel's "Retention" row says so), devices with maintenance disabled, devices of an archived
customer, devices whose enrollment is not confirmed.

## A guard refusal

The run row reads `failed`, class `guard_refused`; nothing was removed. Prune does not run after it; check still does. The worker
tries again 12 hours later, and the refusal repeats until the cause is gone. By reason:

| guard | what it means | what to do |
| --- | --- | --- |
| `future_snapshot` | a snapshot is dated more than 5 minutes after the console's clock: a device clock was ahead, or the console's clock is behind | fix the clock that is wrong (the device page flags CLOCK SKEW). Snapshots already dated in the future keep refusing until that date has passed; do not shorten retention to get rid of them |
| `remove_share` | the dry run would remove more than half of the device's snapshots | first check whether the policy's keep rules were just narrowed by mistake; put them back if so. If the removal is right (typically the first forget of a device with a long, dense history), widen the device's keep rules (a device override) so one forget removes at most half, let one forget succeed, and narrow them again over the next cycles |
| `removes_all`, `removes_newest` | restic proposed removing every snapshot, or the newest one of a group, which `--keep-within` never does | do not work around it. Keep the run row and the log line and report it: the repository or the policy is not what it seems |

A manual override from the console is not in this release (ADR 0034, "What is still M5").

## Prune cadence and storage cost

Prune deletes and repacks data. On a storage target with a minimum storage duration (Wasabi: 90 days pay-as-you-go), set
`maintenance.prune_every_days` to 90 in the customer's policy, and re-check the provider's current terms before quoting
customers (architecture §7.4).
