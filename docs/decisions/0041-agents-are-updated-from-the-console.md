# ADR 0041 - Agents are updated from the console

**Date:** 2026-12-22 - **Status:** Accepted (the operator approved decisions 1-6 as recommended on 2026-12-22) - **Decider:** the operator

## Context

Until now an agent is upgraded only by a newer MSI pushed by an RMM ([deploy/windows/README.md](../../deploy/windows/README.md),
"No self-update"). That needs an RMM at every customer, is a manual step per customer, and nothing shows which device is behind:
the OUTDATED rule (§4.2 row 16) exists, but nothing writes `agent_releases`, so it never has an expected version to compare with.

The operator ruled that the console must be able to update its agents before a second customer is deployed. The design for this
is in architecture M11 (r222 "self-update with signature check, staged channel and rollback", r234 "release channels,
force-update, update window", flow F12, screen S20). This ADR pulls that part forward from M11 and settles what the design left
open: the signing key, the manifest's contents, when an update may run, what happens during a backup, how a broken build is
undone and how a failed update is reported. It also settles a contradiction: architecture §6.1 says the updater "swaps by rename",
while [ADR 0006](0006-windows-packaging.md) makes the MSI the only package.

## Decision

1. **Windows Installer does the install.** The agent downloads the signed MSI, checks it (decision 2) and hands it to
   `msiexec /i <msi> /qn` from a one-shot scheduled task that runs as SYSTEM, so the install is not a child of the service it
   stops. The MSI's own transaction (stop the service, replace the files, start the service, roll everything back on failure) does
   the rest, exactly as for an RMM push. This replaces architecture §6.1's "swap by rename": a rename swap would leave Apps and
   Features and the registered product version wrong and would bypass the MSI's rollback.

2. **Two independent checks before anything installs.**
   - A **release manifest** names what is installed: the product, its `X.Y.Z` version, the minimum Windows build, the MSI's file
     name, size and SHA-256, and the restic version and hash inside it. It is signed with an **Ed25519 release key**. The agent
     carries the public key, set at build time; the private key never touches the console and is kept offline by the operator,
     like the master key. A console that is compromised can withhold an update but cannot produce one an agent accepts.
   - The MSI must carry a **valid Authenticode signature** whose publisher matches the name set in the agent at build time (the
     rule the RMM wrapper already applies).
   - The agent never installs a version lower than or equal to its own.
   - An agent built without a release key never updates itself. That is the default for anyone who builds from source without
     one: they keep upgrading through their RMM, as before.

3. **Rings.** A newly registered release is offered to the **pilot** ring, whose devices take it automatically. The operator
   promotes it to **stable** on the Releases page, and stable devices then take it. **Withdraw** stops a release from being
   offered; devices that already run it keep it (there is no automatic downgrade). Per device the operator can **pin** a version
   (`devices.target_version`) or press **Update now**. A device's target is its pin, else the newest release on its ring that is
   not withdrawn: the same rule the OUTDATED state uses (§4.1, `expected_version`).

4. **When an update runs.** Only while the agent is idle (no backup, restore or forget running) and not within 30 minutes before a
   scheduled backup. The policy gains an **update window**: "any time" (the default) or a daily window in the device's local
   time, which may cross midnight. Update now ignores the window but still waits until the agent is idle. The agent asks for its
   release during its normal check-in; the `update_agent` command only wakes it to ask at once.

5. **A broken build rolls itself back.** Before it hands off, the old agent keeps the previous MSI and a copy of its own
   executable under `C:\ProgramData\CryoBackup\update\` and arms a guard task. The new agent confirms the update with its first
   check-in the console accepts. If no confirmation exists 30 minutes after the handoff, or the guard runs at boot and finds none
   past that deadline, the guard removes the new version and reinstalls the previous one (state is kept: an uninstall never
   touches `C:\ProgramData\CryoBackup`), and the restored agent reports the update as rolled back. That release is not offered to
   that device again until the operator clears it.

6. **How a failed update is reported.** Each device's update state (not seen, pending, waiting with its reason, downloading,
   installing, updated, failed with its reason, rolled back) is shown on the Releases page and the device page. A failed or
   rolled-back update is a **warning in the daily digest**, not an e-mail, because the device still runs a working agent. An agent
   that falls silent after an update is caught by the alarms that already e-mail (not heard, stale). With releases registered,
   OUTDATED has its data and shows "Outdated agent X -> Y"; its alarm stays off unless the existing override turns it on.

7. **The console serves the artifacts.** The agent fetches the MSI over the agent API with its device token, with Range so a broken
   transfer resumes. The console serves only files named by a registered manifest, never a path taken from the URL. It registers a
   release from a releases directory on its own host (the `release-check` job, every 15 minutes, DH14) only if the manifest's
   signature verifies against the release public key in its configuration. The console makes no outbound request for this, and
   endpoints still hold no storage credential.

8. **Versions.** Every release has its own `X.Y.Z`, because Windows Installer compares only those three fields; it is built with
   `CRYO_MSI_VERSION`. An agent whose own version is not a release `X.Y.Z` (a development build) does not update itself. restic
   upgrades ride the MSI.

9. **What the signature covers.** The manifest signs what is installed, not who receives it: the ring is the console's rollout
   decision and is not in the manifest, so promoting a release needs no new signature. The signature names the key it was made
   with, and the agent may trust more than one release key, so a key can be replaced by shipping its successor in a release signed
   with the old one.

## Consequences

- The first agent version with the updater still reaches each PC by one RMM run. Every update after that comes from the console.
- Each release gets one more signing step on the build PC (the release key, behind its passphrase), and the operator copies the
  MSI, manifest and signature to the console's releases directory.
- The release private key joins the master key as something only the operator holds; losing it means the next release must
  be pushed by RMM again with a new key built in.
- `deploy/windows/README.md` "No self-update" and architecture §6.1 "swap by rename" are superseded by this ADR.
- Still in M11 or later, not here: rollout campaign filters, reports, the RMM adapter, the GPO and Intune guide, and the pre-bound
  installer page.
