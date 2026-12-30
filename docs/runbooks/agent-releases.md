# Runbook: agent releases (the release key, building, publishing and rolling out a self-update)

Agents built with the release trust anchors update themselves from the console
([ADR 0041](../decisions/0041-agents-are-updated-from-the-console.md)). This runbook is the operator's side of it: the release
key, the build that signs a release, the copy to the console, the rollout on the Releases page, key rotation and
troubleshooting. What the agent does step by step is in `internal/agent/updater/doc.go`; the build variables and the Event Log
ids are in [`deploy/windows/README.md`](../../deploy/windows/README.md), **Self-update**; the first upgrade to a self-updating
agent is in [`docs/upgrade-notes.md`](../upgrade-notes.md).

Two independent checks stand between the console and an installed MSI, and the console holds neither key:

- the **release manifest** (version, minimum Windows build, the MSI's name, size and SHA-256, the restic version and hash) is
  signed with the **release key**, an Ed25519 key that only the operator holds; the agent carries its public half;
- the MSI's **Authenticode** signature must be `Valid` and its signer's CN or O must be the publisher built into the agent.

A console that is compromised can hold an update back. It cannot make an agent install anything.

## 1. Make the release key (once, on the build PC)

Do this on the build PC, the machine that signs the MSI. Never on the console: the private key never touches it.

```powershell
go build -o cryo-release.exe ./cmd/cryo-release
.\cryo-release.exe keygen --out E:\release-key\release.key
```

- The directory must exist and be writable; `keygen` checks that before it asks for the passphrase, and never overwrites a file.
- The passphrase is asked twice, without echo, at least 12 characters. It is typed, never stored. `--passphrase-file` exists for
  throwaway CI and test keys only; a real release key's passphrase never belongs in a file.
- `keygen` prints the **public key string**, `cryo-release-ed25519:<key id>:<base64>`. It is public: it goes into the console's
  configuration and into every agent build. `cryo-release pubkey --key E:\release-key\release.key` prints it again at any time
  (no passphrase needed).
- **Keep the key file and its passphrase like the master key.** Put a copy of the key file in the offline kit, next to the
  master key copy, and the passphrase where you keep the master key's. Losing either means the next release cannot be signed with
  this key: it then has to be pushed by RMM once more, with a new key built in.

## 2. Put the public key into the console and into the build

**Console** (`config.json`, or the environment; see [`deploy/compose/README.md`](../../deploy/compose/README.md) and
[`deploy/systemd/README.md`](../../deploy/systemd/README.md)):

| key | environment | value |
| --- | --- | --- |
| `releases_dir` | `CRYO_RELEASES_DIR` | the directory you copy releases into, for example `/var/lib/cryobackup/releases` |
| `release_public_keys` | `CRYO_RELEASE_PUBLIC_KEYS` | the public key string(s), comma-separated |

Both empty: updates are off and nothing is offered. One without the other is a configuration error (`cryo-console doctor`
reports it). A `releases_dir` that does not exist when the console starts is a start-up error, so create it first (on a systemd host only after the console has started once, or systemd hands it to the
service user: [`deploy/systemd/README.md`](../../deploy/systemd/README.md) gives the order). The console
only reads it: it may be read-only for the service user.

**Build** (the build PC's environment, read by `deploy\windows\build.ps1`):

| variable | value |
| --- | --- |
| `CRYO_RELEASE_PUBLIC_KEYS` | the same public key string(s) |
| `CRYO_RELEASE_PUBLISHER` | the CN or O of your code-signing certificate's subject, exactly (case does not matter) |

An agent built without these two never updates itself. That is the default for a build from source, and CI.

## 3. Build and sign a release

```powershell
$env:CRYO_RESTIC_EXE          = '<pinned restic.exe>'          # deploy\windows\fetch-restic.ps1 prints it
$env:CRYO_MSI_VERSION         = '0.5.1'                         # strict X.Y.Z, higher than every release before it
$env:CRYO_SIGN_COMMAND        = 'C:\signing\sign-one.ps1'       # your Authenticode signing command
$env:CRYO_RELEASE_PUBLIC_KEYS = 'cryo-release-ed25519:<key id>:<base64>'
$env:CRYO_RELEASE_PUBLISHER   = 'Example Corp'
$env:CRYO_RELEASE_KEY         = 'E:\release-key\release.key'
powershell -NoProfile -ExecutionPolicy Bypass -File deploy\windows\build.ps1
```

Before compiling, the build checks the keys (`cryo-release keys`), that the signing key's public key is among them, that the
version has exactly three fields, and that a signing command is set. After the MSI is built, signed and verified, it checks the
MSI's signer against `CRYO_RELEASE_PUBLISHER`, runs `cryo-release sign` (which asks for the passphrase on the console) and then
`cryo-release verify --msi` against the keys built into the agent. Each refusal names its cause; the exit codes are in the README.

The output folder (`CRYO_MSI_OUT`, default `dist\windows`) then holds the three files of the release:

```
cryobackup-agent-0.5.1.msi
cryobackup-agent-0.5.1.manifest.sig
cryobackup-agent-0.5.1.manifest.json
```

To check them again later: `$env:CRYO_VERIFY_MSI = '<the .msi>'; $env:CRYO_VERIFY_SIGNED = '1'` with `CRYO_RELEASE_PUBLIC_KEYS`
set, then `deploy\windows\verify.ps1`; or `cryo-release verify --pub <key> --manifest <.manifest.json> --sig <.manifest.sig>
--msi <.msi>`.

## 4. Copy the release to the console

The console's `release-check` job scans `releases_dir` every 15 minutes. It reads only `*.manifest.json` files, and only regular
files (a link is refused). Copy so that a scan never sees a manifest before its MSI:

1. the MSI and the `.manifest.sig` first;
2. the `.manifest.json` last; or copy it under a temporary name on the same filesystem and rename it into place.

On a systemd host, for example (the files in `/tmp/release/`):

```sh
cd /tmp/release
install -o root -g cryobackup -m 0640 cryobackup-agent-0.5.1.msi cryobackup-agent-0.5.1.manifest.sig /var/lib/cryobackup/releases/
install -o root -g cryobackup -m 0640 cryobackup-agent-0.5.1.manifest.json /var/lib/cryobackup/releases/.cryobackup-agent-0.5.1.manifest.json.tmp
mv /var/lib/cryobackup/releases/.cryobackup-agent-0.5.1.manifest.json.tmp /var/lib/cryobackup/releases/cryobackup-agent-0.5.1.manifest.json
```

A manifest seen before its MSI is only rejected (`msi_missing`) until the next scan; nothing is registered from it. Leave every
release in the directory: the console serves the MSI to agents from there, and a release whose files are removed can no longer be
downloaded (an agent that needs it reports `download_failed`).

## 5. What the Releases page shows

After the next scan the release is registered on the **pilot** ring. The Releases page lists every registered release, newest
version first, with its ring (pilot or stable), its notes, and how many of the devices it applies to are in each update state.
Files in `releases_dir` that were refused are listed with their reason (section 9). Opening a release lists its rollout by device.

A device's update states: **not seen** (it reports none), **pending**, **waiting** (with `busy`, `before_backup` or
`window`), **downloading**, **verifying**, **installing**, **updated**, **failed** (with its reason), **rolled back** (with
`not_confirmed` or `install_failed`). With releases registered, the OUTDATED state has its data: a device that runs an older
version than its target is OUTDATED; its alarm stays off unless the existing override turns it on.

## 6. Roll it out

Devices are on the **stable** ring unless set to **pilot** on the device. Pilot devices take pilot and stable releases; stable
devices take stable releases only. A device's target is its pin, else the newest release its ring sees that is not withdrawn
and has not rolled back on it.

- **Promote to stable** (Releases page): the release moves from pilot to stable, so stable devices take it too. No new
  signature is needed: the ring is not in the manifest. Promote after the pilot devices show **updated** and have run a backup.
- **Withdraw** (Releases page): the release is offered to no device from now on. Devices that already run it keep it: there is
  no automatic downgrade. To move them back, pin them to an older release only if that release is newer than what they run;
  otherwise publish a new release with a higher version.
- **Pin version** (device page): the device's target is that version, whatever its ring sees. A pin holds: a pinned release that
  is withdrawn, not registered or rolled back on this device offers the device nothing, and never falls back to the ring.
  **Follow ring** clears the pin.
- **Update now** (device page): the console wakes the agent to ask for its target at once. It ignores the update window and the
  retry backoff, but still waits until the agent is idle (no backup, restore or forget) and not within 30 minutes of a scheduled
  backup.
- **Retry update** (device page, after a rollback): clears that device's block of the release and asks the agent to try it again
  at once. A release that rolled back on a device is not offered to that device again until you retry it.
- **Update window** (policy): "any time" (the default) or a daily window in the device's local time, which may cross midnight.
  Outside it a device reports **waiting** (`window`). **Update now** and **Retry update** ignore it.

An agent asks for its release at its normal check-in (about hourly); expect a pilot ring to have taken a release within a couple
of hours of the scan, sooner with **Update now**.

## 7. Key rotation

The signature names its key id, and an agent trusts every key built into it (ADR 0041 decision 9). To replace a key:

1. Make the new key (section 1) and keep it in the offline kit like the old one.
2. Add the new public key to the console's `release_public_keys` (comma-separated, old and new) and restart the console.
3. Build the next release with **both** public keys in `CRYO_RELEASE_PUBLIC_KEYS`, and sign it with the **old** key
   (`CRYO_RELEASE_KEY` = the old key file): every agent in the field trusts it, and the agents it installs trust both keys.
4. Once every device runs a build that carries the new key (the Releases page shows them **updated**, none outdated), sign the
   following releases with the new key. Never sign with a key that is not built into the agents in the field: every one of them
   would refuse it (`unknown_key`).
5. When no device runs a build that trusts only the old key, drop the old key from the next build and then from the console.

A lost or leaked key: build a release with a new key built in, signed with the old key if you still have it and it is not
compromised; otherwise push that release through the RMM wrapper, as for the first self-updating agent.

## 8. Troubleshooting by update state and reason

The device page shows the state and its reason; the PC's Event Log (source `CryoBackup`, ids 1030 to 1039) and
`C:\ProgramData\CryoBackup\logs\agent.log` have the detail. msiexec logs are in `C:\ProgramData\CryoBackup\logs\update-*.log`.

| state, reason | what it means | what to do |
| --- | --- | --- |
| not seen | the device reports no update state. On a self-updating agent that is normal while nothing is on offer to it, also after a release it refused was withdrawn. Otherwise: an agent without the updater (older than 0.5.0), one built without the trust anchors, or self-update off on it | nothing while no newer release is offered. With one on offer, wait an hour or press **Update now**; if it stays, run the RMM wrapper with a self-updating MSI and check `agent.log` for "self-update is off" |
| pending | the agent knows its target and has not started, or it is ready to install and the console did not confirm that it still offers the release (`agent.log` says so; it asks again every 5 minutes) | wait for its next check-in, or **Update now** |
| waiting, `busy` | a backup, restore or forget runs | nothing; it installs when the agent is idle |
| waiting, `before_backup` | a scheduled backup is due within 30 minutes | nothing; it installs after the backup |
| waiting, `window` | outside the policy's update window | wait, or **Update now** |
| failed, `download_failed` | the transfer failed after its retries | check that the MSI is still in `releases_dir` and the device reaches the agent API |
| failed, `size_mismatch` / `hash_mismatch` | the downloaded MSI is not the file that was signed | the MSI in `releases_dir` was changed or truncated: copy it again, or sign again |
| failed, `unknown_key` | the manifest is signed with a key the agent does not carry | key rotation out of order (section 7): sign with a key built into the agents |
| failed, `signature_invalid` / `manifest_invalid` | the signature does not verify, or the signed manifest is not valid | sign the release again; never edit a signed manifest |
| failed, `authenticode_invalid` | the MSI's Authenticode signature does not verify on the PC (also a revocation check that cannot complete; tried again later) | check the signature and the PC's access to the CA's revocation servers |
| failed, `publisher_mismatch` | the MSI is signed, but not by the publisher built into the agent | a new code-signing certificate with another CN or O: build a release with the new publisher and push it through the RMM wrapper once |
| failed, `downgrade_refused` | the target is not newer than the running version. Rarely seen: the console does not offer such a release, and the device page says so and disables **Update now** | pin a newer version, or publish a higher version |
| failed, `unsupported_os` | the PC's Windows build is below the manifest's minimum | upgrade Windows, or pin the device to the release it runs |
| failed, `disk_full` | no room to stage the MSI and the rollback copy | free space on the system drive; it is tried again |
| failed, `install_failed` | msiexec failed (exit code on the device page and in Event 1035); the old version still runs | read `update-install-<version>.log`; **Update now** after fixing the cause |
| failed, with the version the device already runs | nothing failed to install: the rollback copy of that version is missing (Event Log 1038), so the device cannot take the next update | run the RMM wrapper once on it, see below (right after an update the agent also fetches the copy itself, every hour) |
| failed, `internal` | anything else; often a missing rollback copy (Event Log 1038) | see below; otherwise `agent.log` has the detail |
| rolled back, `not_confirmed` | the new version did not check in within 30 minutes; the guard put the old one back | find why the new build could not reach the console (service start, TLS, the network); fix, then **Retry update** |
| rolled back, `install_failed` | Windows Installer's own rollback undid the install | read the install log; fix, then **Retry update** |

**The rollback copy.** Before an update the agent needs a signed MSI of the version it runs in
`C:\ProgramData\CryoBackup\update\current\`. Without one it does not start the update: `failed`, `internal`, Event Log 1038,
"run the RMM installer once on this device". Run the RMM wrapper (`deploy/windows/rmm/install-cryobackup.ps1`) with the MSI of
the installed version, or a newer one: it places the copy. The agent does not wait for the next update to find out: every check
that finds nothing newer (about hourly) also looks for the copy. One that is missing at a second look 10 minutes later is
reported (a file that cannot be read or checked at the moment is not): the device page and the daily digest say so (`failed`, `internal`, with the running version as the release) and Event 1038 comes at most hourly. Once the copy is
back, the next check drops the report. A console with updates off does not show it. After a confirmed update the agent keeps the new MSI there itself;
if that copy is missing, it fetches it again from the console every hour (Event 1038 at most hourly) and starts no further
update until it is in place. **An agent that lost its rollback copy cannot download a running version that was withdrawn**
(the console serves only releases it offers): it reports `failed` every hour until the RMM wrapper runs again on that PC.

**Guard failure** (Event Log 1039, error): the guard could not put the previous version back. It tries again every 10 minutes
and at boot, three times in all. If the last attempt fails, the device runs whatever Windows Installer left: check the service
and reinstall with the RMM wrapper.

## 9. Files the console refused

The Releases page lists each refused manifest with its reason and a sentence that says what to do. Nothing is registered from
it, and the scan repeats every 15 minutes, so a fixed file is picked up by itself.

| reason | cause |
| --- | --- |
| `signature_missing` | no `<stem>.manifest.sig` beside the manifest (copy it) |
| `not_regular_file` / `msi_not_regular` | the manifest, the signature or the MSI is a link or a directory: copy the file itself |
| `unreadable` | a file cannot be read: check the owner and mode (readable by the service user) |
| `unknown_key` | signed with a key not in `release_public_keys` |
| `signature_invalid` | the signature is malformed or does not verify over the manifest |
| `manifest_invalid` | the signed manifest is not a valid manifest |
| `msi_missing` | the MSI the manifest names is not in the directory (yet) |
| `size_mismatch` / `hash_mismatch` | the MSI there is not the file that was signed (a partial copy shows as this until it completes) |
