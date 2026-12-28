# ADR 0044 - The Public folder belongs to the user profiles

**Date:** 2026-12-28 - **Status:** Accepted (the operator decided it on 2026-12-28) - **Decider:** the operator

## Context

The selection preset "All user profiles" is the default policy. The agent expanded it to the profile of every local, domain and
Entra ID account in the registry's `ProfileList`. `C:\Users\Public` belongs to no account, so it was left out, and neither the policy
page nor the documentation said so. Small offices keep shared files there (Public Documents, the Public Desktop). Found in the
updates lab drill: test files in Public Documents were in no snapshot, and the backup was a success.

## Decision

1. **The Public folder counts as one of the profile directories.** Both presets that use them include it: "All user profiles" the
   whole folder, "Documents and Desktop" its Documents and Desktop.
2. Its path is the value `Public` of `ProfileList`; when that is missing or names no folder, the environment variable `PUBLIC`.
3. **Never the Public folder alone.** When the agent finds no user profile, the presets fail as before, and the device alarms. A backup of
   the Public folder only would look like a good backup of the PC.
4. The policy page names the folder in both: "All user profiles and Public", "Documents and Desktop (with Public)".

## Consequences

- It holds for agents from this release on. An older agent leaves the folder out until it is upgraded, whatever the page says.
- To leave its files out, exclude the folder's real path (normally `C:\Users\Public`) in the policy. The folder stays in the list of backed
  up folders, so the two effects below happen all the same.
- The list of backed up folders changes once on each device that uses one of the two presets, as it does when a new user signs in to a
  PC. restic compares a backup with the last one of the same list, so the first backup after the upgrade reads every file again; it
  uploads only data the repository does not have. It runs under the policy's normal run limit (12 hours by default), not the longer one
  of a device's first backup.
- Retention works per list of folders (`--group-by host,paths`, ADR 0034). The snapshots with the old list are a group of their own that
  gets no new ones, so the snapshots the keep rules select in it now stay for good. They are found with `restic snapshots --group-by host,paths`.
  A new user profile has always had the same effect; a rule that ends such groups would be a decision of its own.
