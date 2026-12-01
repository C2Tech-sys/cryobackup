# ADR 0034 - Device retention (forget, prune, check) runs before the pilot, guarded, bounded and lab first

**Date:** 2026-11-30 - **Status:** Accepted (operator, 2026-11-30: "go A") - **Decider:** the operator; recorded and built by ticket P23-RET

This ADR supersedes **ruling C7 of [ADR 0026](0026-the-pilot-slice.md)** ("the pilot runs without forget, prune and check on
device repositories") and its 45-day time box. ADR 0026 is not edited; every other ruling in it stands.

## Context

On production console `b39c762` the lab device C2LAB shows "RETENTION FAILED · forget overdue" on its customer page, and nothing
can clear it:

- The state engine raises MAINT_FAILED, reason `forget_overdue`, when no forget succeeded within twice
  `maintenance.forget_every_days` (default 7) since enrollment (`internal/state/rules.go`, `maintIssue`).
- The worker never ran forget: `Worker.Forget`, `Prune` and `Check` answered "unavailable, M5", and the scheduler only counted
  them and logged "forget, prune and check are scheduled for milestone five and not run by this version".

So every pilot device would turn red 14 days after it enrolled, and every repository would only grow. The operator chose to build
device retention now, before the pilot ("go A").

ADR 0026 refused prune before the pilot for one stated reason: "Prune has never run against a device repository in this product,
its memory and time are unmeasured (lab item L-PRUNE-1), and a client repository is the wrong place to run it first." This ADR
answers it with an order (Decision 6): prune and check run first on the lab device, and the first L-PRUNE-1 numbers come from it.

## Decision

### 1. The maintenance worker runs forget, prune and check on device repositories

Architecture §7.3 steps 0, 2-7 and 9 are built for device repositories (`internal/console/maintain/retention.go`). For a device
whose forget, prune or check is due (`maintenance_schedule.next_*_after` NULL or past), in this order, serialised, holding one
restic slot for the device's whole sequence:

| step | what runs | notes |
| --- | --- | --- |
| a | `restic forget --json --dry-run --host <device id> --group-by host,paths <keep flags> --keep-within <D> [--keep-tag <t>]...` | the policy's preset or custom rules; `--keep-within` always present; never `--prune` |
| | **safety guard** (Decision 2) | a refusal ends forget here: nothing is removed |
| b | the same `forget` without `--dry-run` | only when the guard passed and the dry run removes something. A dry run that removes nothing is a successful forget |
| c | `restic prune [--max-unused <p>] [--repack-cacheable-only]` | when due (`maintenance.prune_every_days`); never after a guard refusal; no JSON, numbers parsed by `restic.ParsePruneText` |
| d | `restic check --json` | when due (`maintenance.check_every_days`); structure only; `num_errors` or broken packs make it failed with the counts; `suggest_repair_index` and `suggest_prune` are recorded, never acted on |
| e | `restic unlock` (stale locks only, never `--remove-all`) | when a run may have left a lock: it was stopped, or it exited with a code other than 0, 3, 10, 11 or 12 |

- **Exit 11 is a deferral everywhere** (run outcome `deferred`, reason `lock`; `deferred_count + 1`; retried 15 to 60 minutes
  later; after 3 consecutive deferrals one stale-lock `unlock`), never a failure. Exit 3 on forget is `partial`.
- **Records (§7.3 step 9).** One `runs` row per operation: origin `console`, kind `forget` / `prune` / `check` / `unlock`, trigger
  `schedule`, outcome, exit code, error class, and parsed counts in `stats` only (forget: snapshots, groups, keep, remove,
  removed, guard verdict; prune: the summary numbers; check: num_errors, broken_packs, the two suggestions). Never restic's text,
  never a path. `maintenance_schedule.last_*_at`, `next_*_after` (a success: the cadence minus a jitter of up to a tenth of it,
  at most 12 hours, so the next run is never later than the cadence; a failure or refusal: 12 hours, jittered by up to an hour),
  `consecutive_failures` (a failure increments it, a success resets it). The forget-success time the state engine reads is the
  newest `runs` row of kind `forget` with outcome `success`.
- **A run that times out is failed** (class `unknown`, `stats.timed_out`), so a prune that never finishes is loud; a run stopped by
  shutdown or a lost lease is `interrupted` and stays due.
- **The admin-path methods** `forget`, `prune` and `check` now run (trigger `manual`). `forget` without `dry_run` is the same
  guarded sequence: the console cannot remove snapshots past the guard. Exit 11 is a result with outcome `deferred`, as the
  adminpath contract says ("Deferral is not an error"). No console page calls them yet (Decision 7). The methods go through the
  same session as the scheduler: step 0 (`store.MaintainableWhere`, read fresh) refuses a retired, purging, schedule-disabled,
  archived-customer or unconfirmed device with the adminpath error `not_applicable` (409) before any restic call, and each call
  takes the per-device lease under a holder of its own (renewed while it runs; `busy` when another holder has it, so an RPC never
  runs beside a scheduled prune of the same device).
- **A drill console never runs any of this.** `DrillLoop` starts no scheduler, the drill backend refuses the four methods on the
  socket, and the Worker refuses forget, prune and check in process and skips the retention step in drill mode.

### 2. The safety guard

A forget's dry run is refused (run failed, error class `guard_refused`, MAINT_FAILED raised, a path-free warning in the worker
log with the reason, the snapshot count and the removal count) when, checked in this order:

| reason | rule | why |
| --- | --- | --- |
| `future_snapshot` | the newest snapshot is later than now plus `state.FutureSkewAllowed` (5 minutes) | restic measures `--keep-within` and every keep rule from the newest snapshot of a group; a snapshot "from the future" moves the windows and lets real history age out |
| `removes_all` | every snapshot of the device would be removed | |
| `removes_newest` | the newest snapshot of any group would be removed | `--keep-within` always keeps it, so restic proposing it means something is wrong |
| `remove_share` | more than **50 %** of the device's snapshots would be removed (`guardMaxRemovePercent = 50`; exactly half is allowed) | architecture §7.3's proposed value. A weekly forget in steady state removes a week of aged-out snapshots, far below half |

A dry run that does not exit 0 with a readable document is never followed by the real forget (failed, class from restic, or
`parse`).

**"Implausibly old" (§7.3) is not a refusal.** restic measures every keep rule from the newest snapshot of the group, never from
now, so the snapshots of a device that stopped backing up are not aged out by forget. A threshold on the age of the newest snapshot
would only alarm an offline device, which STALE already does.

**Known case the guard refuses although it is legitimate:** the first forget of a device with a long history and frequent backups
(for example 60 days of hourly backups under `1_year_gfs`: about three quarters would go). There is no override in this release.
What to do is in `docs/runbooks/device-retention.md`: widen the policy's windows for that device so that each forget removes at
most half, and narrow them back over a few forget cycles. C2LAB (about 20 days of history) is well under the limit.

### 3. Applicability (step 0)

Retention never runs on, and the state engine raises no forget overdue for:

- a **retired** device, any retired device (ADR 0016 and ADR 0030: its archive must stay restorable). RETIRED already suppresses
  every device alarm;
- a **purging** device (always retired as well; checked explicitly);
- a **customer-held** key, whether the customer or the device's active escrow row says so: the console has no password; growth is
  reported, not controlled. The device page's escrow panel now says so in a "Retention" row;
- a device with `maintenance_schedule.enabled = 0`;
- a device of an **archived** customer, and a device whose enrollment is **not confirmed** (no repository content yet).

The state engine's facts (`store.factLoader`, `MaintFacts`) apply the same predicate as the worker's step 0
(`maintain.candidates`). Before this ADR they differed in three cases, each a false alarm: a customer switched to customer-held
whose devices keep an escrowed row, an archived customer's devices, and unconfirmed devices. An escrowed, active, confirmed device
that is overdue stays loud.

### 4. The step runs beside the scheduler pass, bounded

The retention step does **not** run inside the scheduler pass (`RunOnce`). One prune can take hours, and the pass must keep
finishing: banner C07 calls a scheduler that has not finished for 30 minutes stopped, and the loop starts the self-backup and the
next usage refresh only between passes. So the retention step runs beside the pass, as the self-backup does (ADR 0029): the loop
starts one per tick when none runs in the process.

- **Bound:** at most `retentionDevicesPerStep = 3` devices per step, and none started after `retentionStepBudget = 1 h`. The first
  step after the upgrade finds every device due (`next_*` NULL); three devices a step keeps each step short enough to notice a
  shutdown or a lost lease between devices, and the next step starts on the next tick. Devices are taken in id order, which is
  enrollment order (ids are ULIDs).
- **One slot, and one left over.** The step holds one restic slot (`CRYO_MAINTAIN_MAX_STREAMS` default 2, `MaxConcurrent` 4). It
  starts an operation (forget, prune or check) only if, with its own slot held, at least one slot is still free for browse, usage
  refresh, escrow verify and purge; otherwise it defers that operation and the rest of the device's sequence (not a failure, no
  runs row, due again 15 to 60 minutes later, counted as `no_room` in the step's log line). Two downloads plus the self-backup
  plus the step's own slot are all four at the defaults, so a multi-hour prune cannot start then. The check is made when each
  operation starts: a self-backup that starts during a prune takes the last slot by its own rule (`selfSlotRoom`), so the
  guarantee is "never start into a full table", not "never full". The step waits at most 30 seconds for a slot per device; none
  free is a retry 15 to 60 minutes later, not a failure.
- **Eligibility is read again.** `candidates` is read once at the start of a step, which can last an hour. After the device lease
  is taken the session re-reads step 0, and it is read again immediately before the real forget, before the prune and before the
  check: a device retired (or set purging, disabled, archived, customer-held) meanwhile gets nothing more and nothing is
  recorded as a failure (`ineligible` in the step's log line). A forget refused between its dry run and its real run closes its
  run row as `interrupted`.
- **Leases.** The step takes the per-device lease under a holder of its own, so the pass's usage refresh in the same process cannot
  take or release a device whose prune runs, and renews it every third of its TTL while an operation runs. If another holder takes
  it, the operation is stopped. Every operation is bounded by its own timeout (forget 9 min 50 s each run, prune and check
  5 h 55 min, unlock 55 s), so no run outlives its lease. The scheduler lease is not held by the step.
- `maintain --once` (and so `cryo-console self-backup run` and `verify`, which use it) does not run the retention step: it would
  make those commands wait for prunes. The `--once` summary line prints `retention_due=<n>` where it printed `m5_due`.

### 5. Prune economics: an operator decision, not changed here

The policy default `maintenance.prune_every_days` stays **30** (`internal/policy/policy.go`). Architecture §7.4 says a storage
target with a minimum storage duration (Wasabi: 90 days pay-as-you-go) should prune quarterly: an object deleted before its
minimum is billed for the rest of it, and a repack writes new packs that start a fresh clock. **For a Wasabi bucket set
`maintenance.prune_every_days` to 90 in the customer's policy** (and consider `maintenance.repack_cacheable_only: true`), and
re-check the provider's current terms before quoting customers. `storage_targets.default_prune_cadence_days` exists but is not
read: a policy always carries `prune_every_days`.

### 6. Lab first

Prune and check run first on the lab device C2LAB, not on the pilot client:

1. Deploy this build while the pilot client has no device enrolled, or before its first backup.
2. The first retention step after the start takes C2LAB (it is due, and it is the oldest device). Check its run history: forget,
   prune and check `success`; the worker log line `restic run finished` of kind `prune` carries the prune's wall time
   (`elapsed_ms`). Record that number and the repository size as the first **L-PRUNE-1** measurement (the live test of this
   ticket gives a lower bound: 12 snapshots, 1.1 s).
3. Only then enroll or back up the pilot client's devices.

### 7. What is still M5

- `check --read-data` / `--read-data-subset` (the policy field `maintenance.read_data_subset` is not read yet);
- the governance bypass (§7.3 step 10, `--s3-bypass-governance-retention`; `BypassGovernance` stays refused);
- the `hold` command of step 1 (the pre-flight skips a busy device; it does not delay the agent's next start);
- manual retention runs from the console UI (and so an operator override of a guard refusal);
- usage views (the "next prune" date, growth charts).

## Consequences

- Repositories stop only growing: forget weekly, prune and check monthly by default.
- A device's forget-overdue alarm can now be cleared by the worker; on an escrowed, active device it is still raised when forget
  does not succeed for twice the cadence.
- MAINT_FAILED can now come from a real failed forget, prune or check, or from a guard refusal; the run history shows which.
- The first steps after the upgrade run prune and check on every eligible device, three devices a step, one at a time.
- The guard refuses the first forget of a device whose history is long and dense; Decision 2 says what to do.
- Peak memory of prune is not measured by this build (L-PRUNE-1 stays open for memory and for large repositories).
