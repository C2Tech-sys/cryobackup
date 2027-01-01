# Upgrade notes

What an operator must check before replacing the console binary with a newer release. Each section
names the release line it applies to; read every section between the version you run and the one
you install. Run `cryo-console doctor` with the new binary and your current config.json before you
apply the upgrade: it reports every configuration problem the new console would refuse to start
with, without starting it. Doctor is safe to run before the upgrade, and beside a running console:
it opens the database read-only, changes no data and applies no migration, and runs no checkpoint,
so the database file and its WAL stay as they are; it may create the -shm and an empty -wal file.
Run it as the service account the console runs as: to read the database SQLite must be able to
create the -shm file next to it, and doctor says so when it cannot. On a database older than the binary it prints the recorded
schema version, the version the first start will migrate it to and the pending migrations, and
reports the checks that need the new schema as NOT CHECKED.

## The next console release: start conditions are no longer offered

The policy editor and the device Policy tab offered start conditions (battery floor, metered connections, idle, VPN, Wi-Fi
networks to avoid). **No agent has ever acted on them**: a due backup starts whatever they say. They are hidden until an agent does.

- Nothing stored changes. A policy keeps the values it holds, and the API still accepts them.
- A device override that holds one shows it on the device's Policy tab, marked "not used yet". **Clear all overrides** removes it.
- If you relied on one to keep laptops from backing up on battery or on a phone's connection, it did not do that. Use the backup
  window and the bandwidth limits for now.

## Agent 0.5.0 and console schemas 11 and 12: agents update themselves from the console (ADR 0041)

Agent 0.5.0 is the first agent that can update itself from the console
([ADR 0041](decisions/0041-agents-are-updated-from-the-console.md)). **It reaches each PC by one run of the RMM wrapper**, like every
agent before it; after that, updates come from the console, and the RMM run stays the fallback. The whole procedure (the release
key, the build, the copy, the rollout) is [`docs/runbooks/agent-releases.md`](runbooks/agent-releases.md).

**Order: the console first, then the agents.** An agent 0.5.0 asks the console for its release and reports its update state in every
heartbeat; a console before this release does not know either.

**The console.**

- **Schema 11.** `0011_agent_updates` adds two tables (`device_update_state`, `device_update_blocks`) and one nullable column
  (`agent_releases.promoted_at`); nothing existing is rebuilt and no row is made up. The first start of the new binary applies it.
  **Going back to a console with schema 10 needs the database copy `cryo-upgrade.sh` made**; an older binary refuses a schema 11
  database. Run `cryo-console doctor` first: it prints the pending migration.
- **Two new configuration keys**, both empty by default, which keeps updates off: `releases_dir` (`CRYO_RELEASES_DIR`), the directory
  the operator copies signed releases into, and `release_public_keys` (`CRYO_RELEASE_PUBLIC_KEYS`), the release public key(s) their
  signatures must verify against. One without the other is a configuration error (`doctor` reports it); a `releases_dir` that does not
  exist when the console starts is a start-up error, so create it first (on a systemd host after the upgraded console has started
  once, in the order the systemd README gives, so that it stays owned by root). On a systemd host it must not be under `/home`
  (`ProtectHome=yes`): use `/var/lib/cryobackup/releases`. In compose, `RELEASES_DIR` is mounted read-only at `/releases`. See
  [`deploy/systemd/README.md`](../deploy/systemd/README.md) and [`deploy/compose/README.md`](../deploy/compose/README.md). The private
  key never goes on the console.
- **Schema 12.** `0012` stores why a device holds its backups. An agent 0.5.0 whose journal, state directory, restic binary or
  repository key stops every scheduled backup is now FAILED, critical, reason `agent_blocked`, also right after a good backup
  ([ADR 0042](decisions/0042-a-device-that-cannot-back-up-says-so.md)). Older agents do not report it.
  In the 10 minutes in which a cleared alarm of this kind is still open, the daily digest lists the device under Warnings.
- **With updates on**, the `release-check` job registers each signed release it finds in `releases_dir` every 15 minutes, on the pilot
  ring; the Releases page shows them with **Promote to stable** and **Withdraw**, and the device page gains **Pin version** /
  **Follow ring**, **Update now** and **Retry update**; the policy gains the **Update window** ("any time" by default). With releases
  registered, OUTDATED has its data: a device that runs an older version than its target is OUTDATED; its alarm stays off unless
  the existing override turns it on.
- **With updates off** nothing changes for devices: no release is offered, and every device's update state is "not seen".

**The agents.**

- **Build 0.5.0 with the trust anchors**: `CRYO_MSI_VERSION=0.5.0`, `CRYO_RELEASE_PUBLIC_KEYS`, `CRYO_RELEASE_PUBLISHER` and, to sign
  the release, `CRYO_RELEASE_KEY` ([`deploy/windows/README.md`](../deploy/windows/README.md), **Self-update**). An agent built without
  them (the default for a build from source) never updates itself and keeps upgrading through the RMM, as before.
- **Push 0.5.0 once through the RMM wrapper** (`deploy/windows/rmm/install-cryobackup.ps1`, this release's version). Besides
  installing, the wrapper now leaves the verified MSI in `C:\ProgramData\CryoBackup\update\current\`: the rollback copy the agent
  requires before it installs any update. An agent 0.5.0 installed some other way (by hand with `msiexec`, by another tool) has no
  rollback copy and refuses to update (state `failed`, reason `internal`, Event Log 1038) until the wrapper runs once on it.
- **After that**, each release is built and signed on the build PC and copied to `releases_dir`; pilot devices take it, stable devices
  after **Promote to stable**. Keep the RMM wrapper on its schedule anyway: it is the fallback for an agent whose update failed or
  whose rollback copy is gone.
- **New Event Log ids 1030 to 1039** (the self-update; one line each in the README). An RMM rule that alerts on warnings and
  errors from source `CryoBackup` now also sees 1035 (an update failed), 1036 (rolled back), 1037 (a misbuilt agent), 1038 (no rollback
  copy) and 1039 (the guard could not roll back).
- **New Event Log id 1014, error**: the agent's journal cannot be read or written and its scheduled backups are held (it used to
  start one backup after the other). A backup result it could not store is stored as soon as the journal takes it. Add it to an RMM rule that lists ids
  ([ADR 0042](decisions/0042-a-device-that-cannot-back-up-says-so.md)).
- **A PC whose clock was ahead and is set right** makes one backup and goes on with its schedule. It used to make one after the other,
  or none, until the clock had caught up ([ADR 0043](decisions/0043-a-clock-set-back-does-not-stop-or-repeat-backups.md)).
- **The Public folder is backed up too** ([ADR 0044](decisions/0044-the-public-folder-belongs-to-the-user-profiles.md)). The selections
  "All user profiles" and "Documents and Desktop" now include `C:\Users\Public` (shared documents, the shared desktop); before, it was
  left out and nothing said so. **This is the agent's work:** the upgraded console names the folder for every device at once, but a PC
  backs it up only when its own agent is upgraded. Test builds numbered 0.5.x or 0.6.x from before this change do not have it.
  The first backup after the agent upgrade reads every file again and uploads only what is new. The policy's limit "Cancel a run after"
  (12 hours by default) applies to it, not the longer limit of a first backup: raise it first for a PC that needs longer to read.
  Retention counts the snapshots from before the change separately, so some of them stay for good (the ADR says how to find them).
- **New tooling on the build PC:** `cryo-release` (`go build ./cmd/cryo-release`) makes the release key and signs releases; `keygen`
  now checks that `--out`'s directory exists and is writable before it asks for the passphrase. `build.ps1` has a new exit code 7
  (the release manifest was not signed or did not verify). A signed release's MSI is named `cryobackup-agent-X.Y.Z.msi`; an unsigned
  or anchors-only build keeps `cryobackup-agent.msi`.

## The next agent release: Event Log 1013, a calmer service stop, a patient `--repair-acl`

Install the new MSI over the old one, as for any agent release ([`deploy/windows/README.md`](../deploy/windows/README.md)). The
console is not involved: no wire format, journal schema or recorded outcome changes, and a console of any version in use works
with it. No setting.

- **A backup that the agent's stop interrupted writes Event Log 1013, a warning** ([ADR 0038](decisions/0038-an-interrupted-backup-is-an-event-log-warning.md)):
  the service stopped, the machine shut down, or the power went while a backup ran. The text is `backup interrupted:`
  and how the run ended (`interrupted`, or `abandoned` for a run the next start finds open after a power cut), never a path. It is
  one event per run, written by the process that closes the run in the journal, so after a power cut it appears at the next start. A
  backup that was cancelled writes none. An RMM rule that matches 1010 to 1012 is unaffected; add 1013 to a rule that
  should see interrupted backups. Nothing is lost: the schedule and catch-up try the run again.
- **`--repair-acl` waits for a held file.** Moving an untrusted state directory aside used to stop at the first "Access is
  denied", which a virus scanner or indexer that holds a file in the tree for a moment can cause. It now retries that error
  and "sharing violation" for about 5 seconds, scanning the tree for reparse points again before each try. A file that stays
  held fails as before, after those 5 seconds; any other error fails at once.
- **The service stops sooner after a restore was cut short.** The unlock that follows a stopped restore no longer reads the
  repository's locks while the service is stopping (on a slow gateway that could hold the stop for up to two minutes). The
  start that follows unlocks again and checks them.
- **The unlock check no longer loses a lock to a reused process id.** An entry the agent keeps for a restic it killed stays
  until that process's lock is gone from the repository, even when Windows has given the same process id to a restic that
  runs now.
- **`agent.log`:** a service stop that cuts the snapshot listing after a backup is one INFO line
  (`snapshot list was cut short by the service stop`, class `interrupted`); it was a WARN with an empty class. The WARN for any
  other failure now always carries a class.

## The next console release: offline periods are kept, the digest names a missed run (ADRs 0039 and 0040, schema 10)

The console now keeps, for good, each time it did not hear from a device for ten minutes or more
([ADR 0039](decisions/0039-offline-periods-are-kept.md)). Raw heartbeats are deleted after 24 hours, so until now nobody could tell
later whether a PC that missed a run had been off. No setting, no new configuration key, and nothing on the agent changes.

- **Schema 10.** `0010_offline_periods` adds one table and alters nothing else. The first start of the new binary applies it.
  **Going back to a console with schema 9 needs the database copy `cryo-upgrade.sh` made**; an older binary refuses a schema 10
  database. Run `cryo-console doctor` first: it prints the pending migration.
- **The record starts with the upgrade.** Earlier periods are not made up. The upgrade itself is far shorter than ten minutes and
  leaves no row. If the console is down for several minutes, the devices get one each, marked with the time the console
  started: an agent may take up to six minutes to come back, so an outage of seven minutes can already leave some.
- **Not shown in the interface yet.** The query is in [`docs/lab/p22-acceptance.md`](lab/p22-acceptance.md), under the SLA tally.
- **The daily digest names a device that missed a scheduled run** ([ADR 0040](decisions/0040-the-digest-names-a-missed-run.md)).
  It used to count it in the headline ("1 missed a scheduled run") and list it nowhere. It is now a line under Warnings, with the
  time it became MISSED and the time of its last backup, and it counts in the Warnings number of the totals line and in the
  Attention tile. A missed run still does not alarm: no mail of its own, and on a day with nothing else the headline and the
  subject keep their words ("2 of 3 devices backed up, 1 missed a scheduled run"). On a day that is not all clear for another
  reason the missed line counts among the warnings there too: "1 critical, 1 warning" where it read "1 critical, 0 warnings". A
  rule in a mail client that matches the subject's warning count sees the difference. A device left out of the digest by its
  policy is still only counted.

## Critical console conditions are mailed (ADR 0037, schema 9)

This build mails a critical condition of the console itself, and lets the heartbeat ping cover a mail outage
([ADR 0037](decisions/0037-critical-console-conditions-are-mailed.md), which extends ADR 0020 decisions 4, 6 and 12). Before it,
the gateway could be down and nothing went out until devices turned STALE or the daily digest listed it. No new
configuration key.

- **Schema 9.** `0009_console_episodes` rebuilds `alarm_episodes` so an alarm episode can belong to the console
  (`subject_type` `console`, no device and no customer); existing rows are copied unchanged, with their indexes. The
  first start of the new binary applies it. **Going back to a console with schema 8 needs the database copy
  `cryo-upgrade.sh` made**; an older binary refuses a schema 9 database. Run `cryo-console doctor` first: it prints
  the pending migration.
- **What is mailed now.** Every critical banner except C03 and C06: gateway unreachable (C01), storage (C02), agent API
  (C04), a certificate (C05), maintenance worker down (C07), no active devices (C08), partial data (C09), database
  (C11), master key (C12), digest not delivered (C14), storage quota (C15), a retired gateway login (C17), the host
  stall (`host_stalled`), purge (`purge_not_finished`), the worker's drill mode, and any critical banner a later build adds.
  It goes to the recipients with the alerts switch **2 minutes after the banner appears**, in the same message as
  device and customer alarms of that pass (a "Console" group first), and one recovery notice follows when it ends.
  A condition that ends sooner sends nothing. Warnings are not mailed. A console alarm cannot be acknowledged or
  snoozed, and a suspended customer does not mute it. Mail that carries only device or customer alarms is unchanged.
- **The first pass after the upgrade mails conditions that already stand.** An episode opens for each critical banner
  the console shows, so a condition that stood before the upgrade (a certificate in its last week, a quota over 90 %)
  is mailed once, 2 minutes after the console's first evaluation. Clear or accept them on the board first if you
  do not want that message. The upgrade's own restart does not mail: an alert goes out only while the condition is
  still critical after 2 minutes. An alarm that was open before the restart is not closed and mailed as resolved
  because the new process has not checked yet: it ends only when the newest check of its condition passed (next item).
- **An alarm ends on evidence, not on a timer.** After a restart or a crash the console's probes start from zero and a
  banner can be missing only because its probe has not run, has failed fewer times than the banner needs, or is held
  up (a probe lease the dead process left behind blocks the new prober for up to 3 probe intervals). The code that
  raises each banner therefore also says which conditions it cannot rule out, and an open console alarm stays open
  while its banner shows at any severity or its condition is in doubt. It closes, with one recovery notice, at the
  first pass that has a passing check. This holds for every `health_prober.interval_s` and `agent_probe.interval_s`.
  A doubt is never shown on a page, opens nothing and mails nothing. One doubt lasts long by its nature:
  `host_stalled` is in doubt for 24 hours after a start, because a restart forgets every stall, so an open stall
  alarm ends 24 hours after the start at the earliest. A condition whose check cannot run (no `gateway_url`, no `public_url`) stays in
  doubt, and its alarm stays open, until it can. With no smtp block C03 is never raised, whatever failed before, so removing
  the block ends an open C03 and the heartbeat ping is sent again. Failures from before count again when a block is put back,
  until a message is accepted: send a test mail to a recipient after changing the relay.
- **One exception: a gateway alarm raised by the devices alone.** When half of a fleet of five or more reports that it cannot reach the
  gateway while the console's own check passes, C01 ends when too few of them still report it, also when they went silent.
  Silent devices raise their own alarms.
- **An alert whose send and retries all fail is not sent again.** About 20 minutes of failed sends (the first and three
  retries) leave the alert unmailed, as for a device alarm (ADR 0020 decision 9); the episode stays open and is not
  re-mailed when the relay returns. C03 then stands, so the ping stays withheld and the outside monitor calls.
- **A banner id this build does not know is still mailed**, under its own text; an id with characters outside letters, digits and
  `_` is mailed under an alarm type with those characters replaced by `_` (cut at 40).
- **C03 and C06 are not mailed, and C03 stops the ping.** Alert e-mail that cannot be delivered (C03) would travel through
  the relay that fails, and stalled alerting (C06) is the job that would mail it. They are the outside monitor's: the
  heartbeat ping (`healthcheck_ping.url`) is now **withheld while C03 has stood for 2 minutes** (job class
  `mail_failing` on the System page), as it already is while the evaluator is unhealthy, so the monitor reports the
  missing ping. When sends have failed, C03 ends with the next message the relay accepts for a configured recipient, and from
  this version a test mail to a recipient's address counts: send one from the e-mail settings page rather than wait for the next
  digest. A test to any other address, or a passing connection check, does not end it. An alert that still waits for a retry
  can hold C03 for some minutes more. A test mail the relay refuses (a mistyped address, for example) raises C03 until a
  message or test to a recipient is accepted; if the refused address was no recipient's, any accepted test clears it. The
  result of a test says when its address is none of the recipients. With no ping URL, or a monitor that mails through the same relay, a mail outage is visible on
  the board only.
- **A long mail outage looks like a dead console to the outside monitor.** While it reports the missing ping it
  cannot also report that the console died; the operator is already called.
- **Slow conditions mail twice.** One that comes and goes slower than every 2 minutes sends an alert and a recovery each
  time.

## Device retention now runs (ADR 0034)

This build ends ruling C7 of ADR 0026: the maintenance worker now runs forget, prune and check on device repositories
([ADR 0034](decisions/0034-device-retention-runs-before-the-pilot.md)). It replaces the 0.4.0 bullet "No forget, prune or check on
device repositories during the pilot", below. No schema change and no new configuration key.

- **The first steps after the upgrade run everything once.** Every eligible device has `next_*` empty, so its first retention
  runs forget, prune and check. The worker takes three devices a step, one operation at a time, beside its normal pass (usage
  sampling, escrow verify and the self-backup are not held up), so a fleet is worked through over several minutes to hours,
  depending on repository sizes. A device's "forget overdue" clears when its forget succeeds.
- **A new device with no snapshots yet** (retention can reach it before its first backup) gets a successful, empty forget: restic
  prints nothing for it, which is recorded as nothing to remove (`dry_run_only`), not as a parse failure; prune and check succeed too.
- **Eligible** means: an escrowed key, maintenance enabled, not retired or purging, customer not archived, enrollment confirmed.
  Customer-held devices are not maintained; their escrow panel says so, and they can no longer show "forget overdue". The same
  holds for a customer switched to customer-held whose devices still carry an escrowed key, and for an archived customer's devices.
- **Run it on the lab device first.** Deploy before the pilot client has a device backing up, let the first step finish on the
  lab device, and check its run history (forget, prune, check `success`) before enrolling the pilot client. Note the prune's
  `elapsed_ms` in the worker log as the first L-PRUNE-1 measurement.
- **Where to see results:** the device page's run history (kinds `forget`, `prune`, `check`, `unlock`, trigger `schedule`,
  counts only); RETENTION FAILED (MAINT_FAILED) on a device whose operation failed or was refused; the worker log
  (`journalctl -u cryo-maintain`): `device retention step finished` with counts, `restic run finished` per run, and
  `forget refused by the safety guard`.
- **A guard refusal** is a forget run `failed`, class `guard_refused`, with the reason in its counts (`remove_share`,
  `removes_newest`, `removes_all`, `future_snapshot`); nothing was removed, prune is skipped, check still runs, and the worker
  retries 12 hours later. The most likely one after the upgrade is `remove_share` on a device with a long, dense history: more
  than half of its snapshots would go at once. What to do for each reason: [`docs/runbooks/device-retention.md`](runbooks/device-retention.md).
- **Prune cadence and cost.** The default stays `maintenance.prune_every_days: 30`. On a Wasabi bucket (90-day minimum storage
  duration) set it to 90 in the customer's policy, and re-check the provider's terms before quoting customers.
- **`cryo-console maintain --once`** (and `self-backup run` / `verify`) does not run retention; only the running worker does. Its
  summary line now ends `retention_due=<n> skipped=...` instead of `m5_due=<n> skipped=...`.
- **Step counters and the admin-path methods.** The step's log line `device retention step finished` also carries `ineligible` (a
  device retired, set purging, disabled or archived after the step read its candidates: nothing ran, not a failure) and `no_room`
  (an operation deferred so that one restic slot stays free for browse, usage refresh, escrow verify and purge: not a failure, due
  again in 15 to 60 minutes). The admin-path `forget`, `prune` and `check` refuse such a device with `not_applicable` and take the
  device lease (`busy` while a scheduled operation or another call holds it).
- **Rollback:** an older worker stops running retention. The rows written stay valid; devices then show "forget overdue" again
  14 days after their last forget.

## 0.4.0: the pilot slice (ADRs 0026 to 0031)

Release 0.4.0 puts restore in the console, the console's own backup, the escrow recheck and restore from a retired device
into production ([ADR 0026](decisions/0026-the-pilot-slice.md)). The console binary and the agent MSI carry the same version.

**Order: the console first, then the agents.** The console is the one that knows the new restore routes, so upgrade it and
check it before any agent is touched. Agents are pushed afterwards, one site at a time, as any MSI upgrade.

### The console

- **No schema change.** The database stays at schema version 8. A console coming from v0.3.0 (schema 6) still migrates to 8 on
  its first start: read "M4" below.
- **Run `cryo-console doctor` with the new binary first**, as above. It checks the new keys below.
- **New configuration.** None is required to start; a console without them behaves as before, except that C11 is raised (see
  the next section).

| key | environment | what it does | where it is described |
| --- | --- | --- | --- |
| `admin_url` | `CRYO_ADMIN_URL` | the address an operator types to open the console; the link in e-mails | "The "Open the console" link in e-mails is `admin_url`", below |
| `trusted_proxies` | `CRYO_TRUSTED_PROXIES` | the reverse proxies in front of the admin listener whose forwarded headers are believed | "The admin UI behind a reverse proxy", below |
| `drill` | `CRYO_DRILL` | marks a console restored from its self-backup for a drill; **never set it on the production console** | [`docs/runbooks/console-disaster-recovery.md`](runbooks/console-disaster-recovery.md), section 5 |
| (worker only) | `CRYO_MAINTAIN_SELF_PREFIX` in `maintain.env` | the storage prefix of the console's self-backup | the next section |

- **`cryo-console init` writes `"drill": false` and `"admin_url": ""` into every config.json it creates**, set or not. See
  "What a rollback must remove first".

### Turn the self-backup on (CRYO_MAINTAIN_SELF_PREFIX)

The console database is now backed up by the maintenance worker every 6 hours into a restic repository of its own
([ADR 0029](decisions/0029-console-self-backup-is-a-restic-repository.md)). **It is off until you give it a prefix, and an off
self-backup is an alarm**: right after the upgrade the C11 banner reads "no self-backup has been written" and the System page's
"Database self-backup" row says "no self-backup has been written (not_configured: CRYO_MAINTAIN_SELF_PREFIX is not set)". That is intended. To clear it:

1. **Choose the prefix.** It must not equal the device prefix (`CRYO_MAINTAIN_PREFIX`), lie inside it, or begin with it. With
   device prefix `<prefix>`, the worker refuses `<prefix>`, `<prefix>/x`, `<prefix>-console` and `<prefix>x`. Pick a name
   outside it, for example `<self-backup prefix>`. **A prefix that breaks the rule is a configuration error, not a job failure:** `cryo-maintain` refuses to start, prints the reason on stderr and exits 2, and systemd keeps restarting it, so look in `journalctl -u cryo-maintain` (and expect the worker banner C07 meanwhile). Refused: a prefix equal to the device prefix, inside it, beginning with it or containing it; any self prefix while `CRYO_MAINTAIN_PREFIX` is empty (device repositories at the bucket root); and a segment with characters other than letters, digits, `.`, `_` and `-`.
2. **Give the admin key its rights.** The worker writes through the `[admin]` remote, never the gateway. That key needs list,
   get, put and delete on `<bucket>/<self-backup prefix>/*`. An admin key with bucket-wide rights already has them. A key scoped
   by prefix needs the statement in [`deploy/systemd/README.md`](../deploy/systemd/README.md), "Console self-backup". The
   **gateway** key must have no right there: every resource in its policy ends with a slash (`<bucket>/<prefix>/*`, never
   `<bucket>/<prefix>*`).
3. **Set it and restart the worker:**

   ```sh
   # /etc/cryobackup/maintain.env
   CRYO_MAINTAIN_SELF_PREFIX=<self-backup prefix>
   ```

   ```sh
   sudo systemctl restart cryo-maintain
   ```

4. **Check the worker stayed up** (`systemctl status cryo-maintain`), **wait for one pass, then look.** The System page shows the time of the first self-backup and C11 clears. Run
   `cryo-console self-backup verify` once (the disaster-recovery runbook, section 2); it must exit 0.
5. **Run the four storage checks of ADR 0029** on the real account before relying on it: the admin key's rights on the prefix,
   the gateway key's lack of any, the cost of `forget --prune` under your bucket's versioning, and the gateway policy's
   prefix scope.
6. **Keep `CRYO_MAINTAIN_MAX_STREAMS` at 2 (the default).** At 3 the self-backup has no restic slot, the job row says `no_slot`
   and C11 alarms (the runbook, section 6).
7. **Make the offline kit and drill it** (the runbook, sections 1 and 5). The self-backup cannot hold the master key or the
   storage credentials.

### Other behaviour that changes on upgrade

- **Restore.** The device page's "Restore files" opens a wizard: several files and folders as one zip, to the original place,
  or to "A new folder on <host>" ([`docs/runbooks/restore.md`](runbooks/restore.md)). Every restore needs the operator role and
  a two-factor check made in the last 5 minutes. A device restore is refused at once for a device whose agent is older than
  0.4.0 (`agent_too_old`); the zip works for every device.
- **The escrow recheck is on.** Every escrowed key, retired devices included, is opened with `restic cat config` once a week
  by the worker (at most 5 devices a pass), and a key not verified for `escrow_recheck_days` (30 by default) raises
  ESCROW_UNVERIFIED ([ADR 0030](decisions/0030-escrow-rechecked-and-retired-devices-restorable.md)). A console with many devices
  verified only at enrollment can show that warning until the worker has been through the fleet. A policy may set `escrow_recheck_days` to 0 or to 8 days or more
  ([ADR 0033](decisions/0033-escrow-recheck-days-floor-and-read-side-clamp.md)); 0 does not turn the recheck off: every key is
  then always overdue and ESCROW_UNVERIFIED stays raised. Saving 1 to 7 is refused; a stored 1 to 7 is used as 8 (the console logs
  `policy_clamped` once), an API save of that policy is refused until the field is fixed, and a save from the web policy editor
  writes 8. Check your policies before upgrading. A retired device whose check
  fails raises a fleet banner (C22, C22b) instead of its own alarm. The device page has a "Verify now" button (admin role); where your build has none, `POST /api/v1/devices/<device id>/escrow/verify` with an admin API token does the same.
- **A retired device can be restored by download.** Device modes stay refused for it.
- **No forget, prune or check on device repositories during the pilot** (ADR 0026, a 45-day box from the pilot client's first
  backup). Repositories only grow.

### The agent 0.4.0

Install the new MSI over the old one (`msiexec /i`, or the RMM wrapper; `TOKEN` is not needed, the device stays enrolled;
[`deploy/windows/README.md`](../deploy/windows/README.md)). 0.4.0 adds restore to the device
([ADR 0027](decisions/0027-restore-to-the-original-device.md)): it takes a restore command, fetches the selection with its
device token, restores with its own login through the gateway, and reports counts by class, never a path.

- **A console older than this build refuses nothing new.** A 0.4.0 agent under a console older than 0.4.0 backs up exactly as a
  0.3.x agent does: the restore statistics are omitted from backup records, and an older console ignores a field it does not
  know. Such a console cannot create a restore command, so the agent's restore code never runs.
- **A 0.3.x agent under a 0.4.0 console** backs up as before. Device restores to it are refused when the request is made; the
  zip works.
- **Run the SYSTEM lab checks before the first device restore on a production machine**
  ([`docs/lab/p22-agent-system.md`](lab/p22-agent-system.md)). They need the agent's own account, which the build machine could
  not give. If one fails, that device mode does not ship (ADR 0027). The zip download is not affected.
- At its start the 0.4.0 agent removes restore staging folders a cut-short restore left (`<L>:\.cryobackup-restore\<id>`) and
  side folders whose restore did not succeed.

### What a rollback must remove first

A console binary older than the keys refuses a config.json that contains them and does not start
(`json: unknown field "drill"`). This extends "Rolling back after setting `admin_url` or `trusted_proxies`", below. **Before you
put an older binary back, remove from config.json:** `admin_url`, `trusted_proxies` and `drill`. Remove them from the
environment too (`CRYO_ADMIN_URL`, `CRYO_TRUSTED_PROXIES`, `CRYO_DRILL`); an older binary ignores the variables, but a file that
still carries one invites the mistake.

- `cryo-console init` of this release writes `"drill": false` and `"admin_url": ""`, so a config made by it always needs the
  keys removed. `cryo-upgrade.sh` does not edit config.json, and its own recovery path starts the old binary on the config as it
  is: add the new keys **after** the upgrade has been checked, not before.
- If the version you ran before is v0.3.0, the schema-8 rule of "M4" below applies: restore the database copy `cryo-upgrade.sh`
  made, and accept that what was written after it is lost.
- An older console has no restore route: let every queued or running device restore end, or cancel it, before rolling back.
- The self-backup repository stays in storage and stays valid; an older worker does not write to it, so nothing is backed up
  while it runs. Leave the repository where it is.
- Agents: install the older MSI. An older agent does not know `<L>:\.cryobackup-restore` or `C:\CryoBackup-Restore`; look for
  those folders on a machine where a restore was cut short and remove them by hand.

## The admin UI behind a reverse proxy: `trusted_proxies` (ADR draft "trusted proxies")

**New optional config key `trusted_proxies`** (environment override `CRYO_TRUSTED_PROXIES`, entries
comma-separated): the IP addresses or CIDR prefixes of the reverse proxies in front of the admin
listener. Unset, the default, nothing changes. Set, a request whose direct peer is in the list is
recorded with the client address the proxy put in `X-Forwarded-For` (the rightmost entry that is not
itself a listed proxy): audit rows, session rows, the last sign-in address and the per-address login
limit then see the operator's address instead of the proxy's. A request from any other peer is
judged on its own address, whatever headers it carries. With the list set, only a listed proxy may
say `X-Forwarded-Proto: https`; with it unset a loopback or private peer still may, as before. The
agent listener never reads any of these headers. `0.0.0.0/0` and `::/0` are refused (they would trust
everyone), as is any entry that is not an IP address or prefix; `cryo-console doctor` shows the
problem, and prints one `trusted proxies` line naming the list when it is set. Setup:
[`deploy/README.md`](../deploy/README.md), "Admin UI behind a reverse proxy on the same host".

The host of `admin_url` is now also accepted in the `Origin` and `Referer` of a form post or API
call, beside the address the browser connected to and the `public_url` host.

`public_url` and `admin_url` now refuse brackets around anything that is not an IPv6 address, for
example `https://[10.0.0.5]:8080`; write `https://10.0.0.5:8080`. Such a value was accepted before,
but no URL parser of this toolchain reads it (an IPv4 address in brackets is not a valid URL host),
so it never worked: agents could not use it as `public_url` and e-mails carried no link for it as
`admin_url`. A bracketed IPv6 address such as `https://[2001:db8::1]:8443` is unchanged.

## Rolling back after setting `admin_url` or `trusted_proxies`

A console binary older than the key refuses a config.json that contains it, and does not start:
`config: parsing the config file: json: unknown field "admin_url"` (or `"trusted_proxies"`). Before
you put an older binary back, remove the keys it does not know from config.json (and from the
environment, `CRYO_ADMIN_URL` and `CRYO_TRUSTED_PROXIES`, which an older binary ignores but which
are harmless). Two things to know:

- `cryo-console init` from the release that added `admin_url` writes `"admin_url": ""` into the
  config.json it creates, set or not, so a config made by that `init` needs the key removed before
  an older binary can read it. `init` does not write `trusted_proxies` while it is empty.
- `cryo-upgrade.sh` does not handle this; you must. It reads config.json (for `db_path` and the
  listener addresses) but never copies or edits it. The rollback commands it prints on a failed
  start restore the old binary and the database copy, not the config. Its own early recovery path,
  which starts the services again on the old binary when something fails after they were stopped and
  before the new binary is installed, uses config.json as it is: if you added either key before
  running the upgrade, the old binary refuses it and the services stay down. The "doctor before"
  step shows this first, as a `FAIL config` line about the unknown field that the script reports
  only as a warning. Upgrade first, check it, and add the new keys afterwards.

## The "Open the console" link in e-mails is `admin_url`

**Set `admin_url` to get the console link in e-mails.** New optional config key (environment
override `CRYO_ADMIN_URL`): the address you type to open the console, for example
`"admin_url": "https://console.example.net:8080"`. Until now every message linked to `public_url`,
which is the agent API address and serves no console page, so the link never opened the console.
Messages now link to `admin_url` and to nothing else: with `admin_url` unset there is no link and no
button (the plain-text part still says to open the console, without an address), and `public_url`
is never used as a fallback. `public_url` itself is unchanged.

`admin_url` has the shape of `public_url`: `http://` or `https://`, a host name or IP address, an
optional port, an optional trailing slash, no path, user name, query or escapes. A value of any
other shape stops the console from starting, with a message that names the key and does not repeat
the value; `cryo-console doctor` shows the problem before the upgrade is applied.

With mail configured and `admin_url` unset, `cryo-console doctor` prints a warning (not a failure),
`WARN admin_url: admin_url is not set: e-mails carry no console link`, and `serve` logs one
warning at start. With it set, doctor prints `OK admin_url` with the address the links use. System
health shows the same on its own row, "Console link in e-mails", beside "Alert e-mail": a warning
while mail is configured and `admin_url` is not (it raises the overall state to warn, never to
failed), OK with the address when it is set, not applicable when mail is not configured.

## M4: alert e-mail, the daily digest and the heartbeat ping (ADR 0020)

### Schema v8

The console database moves to schema version 8. From v0.3.0 (schema version 6) the first start of
the new binary applies two migrations: `0007_adr19_purge` (device purge and customer delete) and
`0008_m4_alerts` (the `alarm_episodes` table and the digest switch). They run by themselves.

A database that has been migrated cannot be opened by the old binary: it refuses to start with
"database is newer than this binary". Take the backup before the first start of the new binary.
On a systemd host, `cryo-upgrade.sh` does it (deploy/systemd/README.md, "Upgrades"): it copies the
database with its `-wal` and `-shm` files to a new folder under `/var/backups/cryobackup/` before
it installs the new binary, and a rollback restores that copy.

### `smtp.security: "plain"` needs `smtp.allow_plaintext: true`

A relay on port 25 without TLS is accepted only when you opt in explicitly:

```json
"smtp": { "security": "plain", "allow_plaintext": true }
```

(`CRYO_SMTP_ALLOW_PLAINTEXT=true` in the environment does the same.) Without it the console refuses
to start. A plain connection never carries credentials: `smtp.username` together with
`smtp.security: "plain"` is refused as well. Use `starttls` (587) or `tls` (465) for a relay that
needs a login.

### `healthcheck_ping.url` must be https

The optional outbound heartbeat ping (`healthcheck_ping`) now refuses a URL that is not https; plain
http is accepted only for a loopback host (`localhost`, `127.0.0.1`, `::1`). It also refuses a URL
with a user name or password in it, with white space before or after it, or with a port outside 1
to 65535. A refused URL stops the console from starting, with a message that names the key and
never repeats the URL (it usually carries the monitor's token). `cryo-console doctor` shows the
problem before the upgrade is applied. The ping stays off while the URL is empty, the default.

Three things to know about the ping:

- **Set the period and the grace time of the check on the monitor's side**; the console cannot see them, and they
  decide whether an outage is reported at all. For the default interval of 300 seconds use a period of 5 minutes and a
  grace time of 10 minutes.
  The interval varies by 10 %, so one lost ping or a restart of the console can leave about 12 minutes between two pings;
  15 minutes without one is a real outage. For another interval: period = the interval, grace = twice the interval. Then
  test it: the monitor's alert has to arrive, through a channel that does not use the console's mail relay.
- The proxy environment variables (`HTTPS_PROXY`, `NO_PROXY`) are honoured. An https ping goes
  through the proxy as a tunnel, so the proxy sees the monitor's host name, never the path, the
  query or the token in them.
- The console warns (banner C19, "The external heartbeat ping is failing") after three failed pings
  in a row. At the default interval of 300 seconds that is about fifteen minutes; at a long interval
  it is three intervals, up to three days at 86400.

### `cryo-console doctor` checks the mail setup

Doctor now ends with a mail section and a heartbeat line. Without an smtp block it prints one WARN,
"not configured: alert e-mail and the daily digest are off", and nothing in the section can fail
doctor. With one, it checks the block as `serve` and every send do (`mail config`), checks the
password file (`mail password file`: it exists, this account can read it, it is not empty, it holds
one line and, on Unix, it is not open to group or others, which the sender refuses; Windows has no
mode to check, so protect the file with its ACL), then probes the relay live (`mail relay`): it
connects, waits for the greeting, says EHLO, starts TLS as configured, signs in when a user name is
set and quits without sending a message. A failure names the stage and the class word (`dns`,
`refused`, `timeout`, `cert_invalid`, `tls_handshake`, `starttls_missing`, `auth_rejected`,
`protocol` and the rest of the sender's list) with one fixed line of advice; the relay's host and
port are printed, never the user name, the password or what the relay answered. Any FAIL here fails
doctor when the smtp block is present. On a database at the new schema it counts the recipients with
each switch (`mail recipients`) and warns when mail is configured and nobody has the alerts switch,
and when the digest is on and nobody has the digest switch; on an older database these lines are
NOT CHECKED until the upgrade. The `heartbeat ping` line says whether `healthcheck_ping.url` is set
(scheme and host only, never the path or the token), with its method and interval; doctor never
sends the ping, because a ping tells the outside monitor that the console is healthy. Doctor has no
flag that skips network checks: the relay probe always runs.

### The daily digest is on by default, and banner C14 is live

The `daily-digest` job now runs: every day at `digest_local_time` (07:00 by default) in the display
zone it mails the digest to each recipient that has the digest switch, also on days when everything
is green. A console that was stopped at that time sends the day's digest when it starts again the
same day; it never sends a missed day's digest late. Turn it off with the "Daily digest" setting
(`digest_enabled`) if you do not want it.

The digest banners are now judged on every installation:

- No smtp block: the warning "Daily digest not sent: e-mail is not set up. Configure the smtp block
  of config.json, or turn the digest off." It stays until mail is configured or the digest is off.
  (Beside it, the existing "Alert e-mail not checked: SMTP is not configured" warning.)
- Mail configured but no recipient receives the digest: the warning "The daily digest has no
  recipient: it is not mailed to anyone." (C20).
- Mail configured and a recipient set, but the day's digest was not delivered within 30 minutes of
  its time: the critical banner C14, "Daily digest was not delivered."

Right after the upgrade, before the day's digest time has come, C14 can name the previous day's
digest, which the old console never sent. It clears when the day's first digest goes out.

### The messages take the console's dark look (ADR 0022)

The HTML part of the alert, the recovery notice, the daily digest and the test message is now in
the console's dark theme, with the brand mark carried inside each message as an inline image (it
is not remote content: the mail client makes no request to show it). What each message says is
unchanged, and so are the plain-text parts and the subjects, so mail rules that match a subject
keep working. A message is a few kilobytes larger (the mark). A mail client's own dark or light
mode may recolour parts of it; every state is also written as a word. The console's digest
preview and the /design/mail samples load the mark from a new public route, `GET /mail/mark`,
on the admin listener; a reverse proxy that allows only listed paths must allow it as it allows
`/static/`.
