# systemd units (bare-metal alternative to compose)

The same three processes as [`../compose/`](../compose/), with the same flags and the
same trust boundary (architecture §7.1, §8.1):

| unit | runs | credential it can reach |
| --- | --- | --- |
| `cryo-console.service` | `cryo-console serve` | none (database and master key only) |
| `cryo-maintain.service` | `cryo-console maintain --loop` | **admin**: `/etc/cryobackup/rclone-admin.conf`, the `[admin]` remote only |
| `rclone-gateway.service` | `rclone serve restic --append-only --private-repos` | **gateway**: `/etc/cryobackup/rclone-gateway.conf`, the `[store]` remote only |

Use two rclone files, never one: a gateway that can read `[admin]` can delete history.
Cut `../compose/rclone.conf.example` at its marker lines.

All three units run as one unprivileged user with `ProtectSystem=strict`,
`NoNewPrivileges`, `PrivateTmp`, an empty capability set and `LimitCORE=0`.

## Credential isolation (`InaccessiblePaths=`)

One user runs all three processes, so file modes alone would let a compromised gateway read
the admin credential. Each unit therefore hides, in its own mount namespace, what it must
never open (a leading `-` ignores a path that does not exist, so a host without one of these
files still starts):

| unit | `InaccessiblePaths=` |
| --- | --- |
| `rclone-gateway.service` | `-/etc/cryobackup/rclone-admin.conf -/etc/cryobackup/master.key -/etc/cryobackup/config.json -/var/lib/cryobackup` |
| `cryo-console.service` | `-/etc/cryobackup/rclone-admin.conf -/etc/cryobackup/rclone-gateway.conf` |
| `cryo-maintain.service` | `-/etc/cryobackup/rclone-gateway.conf` |

The gateway reads its htpasswd from `/var/lib/cryobackup-auth`, a different directory from
the hidden `/var/lib/cryobackup`. If you move a file named above, move the matching line too.

`cryo-console.service` and `cryo-maintain.service` set `ConfigurationDirectoryMode=0750`, so
the `/etc/cryobackup` they create matches the `install -d -m 0750` below (systemd's default
is 0755 and warns about the difference).

## No data at rest

Same rules as compose ([ADR 0008](../../docs/decisions/0008-no-restored-data-at-rest-on-the-console-host.md),
`../compose/README.md`, "No data at rest"):

* **No crash dumps.** Every unit sets `LimitCORE=0`.
* **Maintenance scratch is in memory.** `cryo-maintain.service` sets
  `CRYO_MAINTAIN_SCRATCH_DIR=/run/cryo-maintain`, a `RuntimeDirectory` on the `/run` tmpfs
  (the worker narrows it to 0700 and empties it at start; it refuses a root, a top-level
  directory, one it does not own, and any path with a symlink in it - `/var/run/...` is
  refused because `/var/run` links to `/run`: use `/run/...`). The worker has no persistent state directory: an old
  `/var/lib/cryobackup-maintain` from an earlier version holds nothing it reads and can be
  removed.
* **Restores stream.** Nothing restored is written to disk. At most
  `CRYO_MAINTAIN_MAX_STREAMS` downloads (default 2, below the worker's 4 restic slots)
  stream at once; `restore_stream.min_bytes` and `restore_stream.window_s` in `config.json`
  (default 65536 bytes in 120 s) cut a download that is too slow, and
  `restore_stream.first_byte_s` (default 300 s) cancels one whose first byte never comes.
* **Swap off or encrypted.** `cryo-console doctor` warns about swap it cannot tell is
  encrypted.

## Install

Binaries: `cryo-console` from your build (`make build`), `restic` 0.19.1 and `rclone`
1.75.1 downloaded from the vendors and checked against their `SHA256SUMS` (the values are
in `../compose/.env.example`), all in `/usr/local/bin`.

```sh
useradd --system --home /var/lib/cryobackup --shell /usr/sbin/nologin cryobackup
install -d -o root -g cryobackup -m 0750 /etc/cryobackup /etc/cryobackup/tls
cp cryo-console.service cryo-maintain.service rclone-gateway.service /etc/systemd/system/
```

Files in `/etc/cryobackup` (none is committed). **Owners and modes matter**: the console and the worker run as
`cryobackup`, so every file they read must be readable by that user, and two files are refused when group or others can
open them. Those two are therefore owned by `cryobackup` itself, not by root:

| file | owner:group | mode | why |
| --- | --- | --- | --- |
| `master.key` | `cryobackup:cryobackup` | `0400` | the service user must read it; `cryo-console doctor` warns about a key open to group or others |
| the SMTP password file (`smtp.password_file`) | `cryobackup:cryobackup` | `0600` | the mail sender refuses a password file that group or others can open |
| `config.json`, `rclone-gateway.conf`, `rclone-admin.conf`, `gateway.env`, `maintain.env` | `root:cryobackup` | `0640` | read by the service user, written by root |
| `tls/*.key`, `tls/*.crt` | `root:cryobackup` | `0440` | what `cryobackup-certsync` installs |

A `master.key` owned by root at 0400 (for example because root ran `cryo-console init`) cannot be read by the service user.
Fix it with
`chown cryobackup:cryobackup /etc/cryobackup/master.key && chmod 0400 /etc/cryobackup/master.key`, then check it:
`sudo -u cryobackup cat /etc/cryobackup/master.key >/dev/null` must print nothing. The same modes are used by the rebuild in
[`docs/runbooks/console-disaster-recovery.md`](../../docs/runbooks/console-disaster-recovery.md), section 3, step 2.

| file | content |
| --- | --- |
| `config.json` | the console config (schema owned by the console config package); see the path table below |
| `master.key` | from `cryo-console init`; `cryobackup:cryobackup` 0400 (see above); back it up offline |
| `rclone-gateway.conf`, `rclone-admin.conf` | the two rclone files; **both remotes need `no_check_bucket`**, see "The two rclone files" below |
| `tls/agent.crt`, `tls/agent.key`, `tls/gateway.crt`, `tls/gateway.key` | see [`../rclone/tls.md`](../rclone/tls.md) |
| `gateway.env` | `GATEWAY_PORT=9443`, `BUCKET=<bucket>`, `PREFIX=<prefix>` |
| `maintain.env` | `CRYO_MAINTAIN_BUCKET=<bucket>`, `CRYO_MAINTAIN_PREFIX=<prefix>`, `CRYO_MAINTAIN_SELF_PREFIX=<self-backup prefix, not beginning with <prefix>>`, optionally `CRYO_MAINTAIN_RESTIC_SHA256=<sha256 of the restic binary>` and `CRYO_MAINTAIN_MAX_STREAMS=<1..3>` |

### The two rclone files

`../compose/rclone.conf.example` has both sections ready to cut (provider, endpoint and
region lines are yours). Whatever the provider, **both remotes carry `no_check_bucket = true`**:
Wasabi refuses rclone's CreateBucket probe on a regional endpoint
(`IllegalLocationConstraintException`, so every enrollment fails with `restic could not reach
the storage`), the gateway key has no CreateBucket permission anyway, and the maintenance
worker creates each device repository through rclone's `Mkdir`.

```ini
# /etc/cryobackup/rclone-gateway.conf (the [store] remote only)
[store]
type = s3
# provider, access_key_id, secret_access_key, endpoint, region ...
no_check_bucket = true
```

```ini
# /etc/cryobackup/rclone-admin.conf (the [admin] remote only)
[admin]
type = s3
# provider, access_key_id, secret_access_key, endpoint, region ...
no_check_bucket = true
```

`config.json` paths for this layout (the compose example uses container paths):

| key | value |
| --- | --- |
| `data_dir` | `/var/lib/cryobackup` |
| `db_path` | `/var/lib/cryobackup/console.db` |
| `artifacts_dir` | `/var/lib/cryobackup/artifacts` |
| `gateway_auth_dir` | `/var/lib/cryobackup-auth` |
| `adminpath_socket` | `/run/cryobackup/adminpath.sock` |
| `master_key_path` | `/etc/cryobackup/master.key` |
| `tls.cert`, `tls.key` | `/etc/cryobackup/tls/agent.crt`, `/etc/cryobackup/tls/agent.key` |
| `releases_dir`, `release_public_keys` | empty (agent self-update off), or see "Agent self-update" below |

Start order does not matter much (`Restart=` covers it), but the gateway needs the
htpasswd file that `cryo-console` writes into `/var/lib/cryobackup-auth`:

```sh
systemctl daemon-reload
systemctl enable --now cryo-console cryo-maintain rclone-gateway
systemctl status cryo-console cryo-maintain rclone-gateway
```

## Console self-backup (ADR 0029)

`cryo-maintain` backs up the console database every 6 hours into a restic repository of its own,
`<bucket>/<self-backup prefix>`, written through the `[admin]` remote. It verifies the newest copy
weekly. Set the prefix in `maintain.env`:

```sh
CRYO_MAINTAIN_SELF_PREFIX=<self-backup prefix>
```

* **Unset or empty** means no self-backup. The `db-self-backup` job row says `not_configured` and
  C11 raises "no self-backup has been written". That is intended: it is loud on purpose.
* **The prefix must not begin with `CRYO_MAINTAIN_PREFIX`.** It may not be equal to it, inside it,
  or the device prefix with more characters appended. With device prefix `cb`, the worker refuses
  `cb`, `cb/x`, `cb-console` and `cbx`. A gateway policy resource written `<prefix>*` also matches
  `<prefix>-console/...`, so such a name could fall inside the gateway credential's reach. An empty
  `CRYO_MAINTAIN_PREFIX` (device repositories at the bucket root) is refused for the same reason.
* **Keep `CRYO_MAINTAIN_MAX_STREAMS` at 2** (the default). At 3 the self-backup has no restic slot,
  its job row says `no_slot`, and C11 alarms.

**Storage rights.** The admin key needs list, get, put and delete on `<bucket>/<self-backup prefix>/*`.
An admin key with bucket-wide rights (the usual case: it creates device repositories) already has
them. An admin key scoped by prefix needs a statement like this one (S3 policy syntax; placeholders
only, use your provider's form):

```json
{
  "Version": "2012-10-17",
  "Statement": [
    { "Effect": "Allow", "Action": ["s3:ListBucket"], "Resource": ["arn:aws:s3:::<bucket>"],
      "Condition": { "StringLike": { "s3:prefix": ["<self-backup prefix>/*"] } } },
    { "Effect": "Allow", "Action": ["s3:GetObject", "s3:PutObject", "s3:DeleteObject"],
      "Resource": ["arn:aws:s3:::<bucket>/<self-backup prefix>/*"] }
  ]
}
```

The **gateway** key must have no right there. End every resource in its policy with a slash
(`<bucket>/<prefix>/*`, never `<bucket>/<prefix>*`). Then check from the storage side that a gateway
login cannot read `<bucket>/<self-backup prefix>/config`. ADR 0029 lists the four checks to run on
the real account before relying on the self-backup.

Check it with `cryo-console self-backup list|run|verify`. To rebuild a console from the
self-backup with only the offline kit, use `cryo-console self-backup restore`. Both are covered in
[`docs/runbooks/console-disaster-recovery.md`](../../docs/runbooks/console-disaster-recovery.md).

## Display time zone and refresh interval: the console's saved value wins (ADR 0012)

`display_timezone` and `refresh_interval_s` in `config.json` are only the starting values.

- An owner changes either one on **Settings** in the console (or with `PUT /api/v1/settings/{key}`). No root, no
  restart: the next page uses the new zone, and the live board follows a new refresh interval within about 15 s.
- Once a value has been saved there, **the saved value wins** over `config.json` on every later start. Until a key
  has been saved, `config.json` supplies it. `cryo-console init` saves the display zone at first run.
- Editing `display_timezone` or `refresh_interval_s` in `config.json` after that therefore changes nothing. The
  Settings page says so: when the saved value differs from the file it shows "config.json says ...; the value saved
  here (...) wins."
- If the saved zone is not a usable IANA name (for example the host's time-zone data changed), the console logs a
  warning at start and falls back to the `config.json` value, then UTC. It does not refuse to start.
- Storage is UTC everywhere; only display changes.

## Agent self-update: the releases directory (ADR 0041)

Agents built with the release trust anchors update themselves from the console. The console registers a release only
from `releases_dir`, and only if its manifest's signature verifies against `release_public_keys`; the private key never
comes near this host. Both keys empty: updates are off. One without the other is a configuration error that
`cryo-console doctor` reports.

| `config.json` key | environment | value |
| --- | --- | --- |
| `releases_dir` | `CRYO_RELEASES_DIR` | `/var/lib/cryobackup/releases` |
| `release_public_keys` | `CRYO_RELEASE_PUBLIC_KEYS` | the release public key string(s), comma-separated, as `cryo-release pubkey` prints them |

- **Not under `/home`.** `cryo-console.service` runs with `ProtectHome=yes`, so a directory under `/home` (or `/root`,
  `/run/user`) is invisible to it and the console refuses to start ("releases_dir is not a directory the console can
  read"). Under `ProtectSystem=strict` every other path is read-only to the service, which is all it needs: the
  console only reads this directory. The unit needs no change.
- **Create it before you set the key** (a `releases_dir` that does not exist is a start-up error), **and only after the
  units have started once.** `cryo-console.service` and `cryo-maintain.service` both declare `StateDirectory=cryobackup`:
  at every start systemd checks the owner of `/var/lib/cryobackup`, and when it is not `cryobackup` it changes the owner
  of the whole tree to `cryobackup`, `releases` included. If `install -d` below runs first, it creates
  `/var/lib/cryobackup` itself as root, and the next start hands `releases` to the service user. In this order the top
  directory already belongs to `cryobackup`, so systemd leaves the tree below it alone:

  ```sh
  systemctl start cryo-console               # once, with releases_dir and release_public_keys still empty
  stat -c '%U:%G' /var/lib/cryobackup        # must print cryobackup:cryobackup
  install -d -o root -g cryobackup -m 0750 /var/lib/cryobackup/releases
  # then set releases_dir and release_public_keys in config.json, and restart cryo-console
  ```

  Owned by root and readable by the service user, so the console can serve the files but cannot change them. Install
  each file `root:cryobackup` mode `0640`. Never `chown` `/var/lib/cryobackup` to another owner: the next start would
  hand `releases` to the service user again (`stat -c '%U' /var/lib/cryobackup/releases` shows it; set it back with
  `chown -R root:cryobackup /var/lib/cryobackup/releases`).
- **Copy order.** The MSI and its `.manifest.sig` first, the `.manifest.json` last, or under a temporary name in the same
  directory and then `mv` it into place: the `release-check` job (every 15 minutes) then never sees a manifest before its
  MSI. Only regular files are read, so do not use links. The commands and the rest of the procedure are in
  [`docs/runbooks/agent-releases.md`](../../docs/runbooks/agent-releases.md).
- Only `cryo-console serve` reads the directory; `cryo-maintain` needs nothing.

## Upgrades

`cryo-upgrade.sh` replaces the console binary. First it checks the new file's sha256 and copies
the database. Then it stops both units, installs the binary, starts the units again and runs
`doctor` before and after. Without `--apply` it runs every check and changes nothing.

```sh
install -o root -g root -m 0755 cryo-upgrade.sh /usr/local/sbin/cryo-upgrade
sudo cryo-upgrade ~/cryo-console <sha256>           # dry run
sudo cryo-upgrade --apply ~/cryo-console <sha256>   # upgrade
```

Each run saves the database (with its `-wal` and `-shm` files) and the old binary to a new
folder under `/var/backups/cryobackup/` (root:root, mode 0700). The service account cannot
write there, so it cannot plant a symlink or swap the rollback binary. The script also reads the
new binary with the caller's own rights, not root's. Otherwise a sudo rule for it would let the
caller read any file on the host. Nothing deletes these copies, so remove old ones yourself.
If the new binary does not start, the script prints the rollback commands. They include a
sha256 check of the saved binary. The old binary cannot
open a schema that the new one has migrated, so a rollback restores the database copy as well,
and anything written after the copy is lost.

To let a deploy account upgrade without a password, give it this script and nothing else.
Run `visudo -f /etc/sudoers.d/cryo-upgrade` and add:

```
deploy ALL=(root) NOPASSWD: /usr/local/sbin/cryo-upgrade
deploy ALL=(cryobackup) NOPASSWD: /usr/local/bin/cryo-console doctor --config /etc/cryobackup/config.json
```

The script is owned by root, so that account cannot edit it. It can still install any console
binary it holds. The hash proves the file is the one the caller named, not that the file is safe
to run. Grant this only to an account you would trust to build and copy the binary.

## After every change to a unit

Run L-APPEND-1 against the gateway ([`../rclone/append-only-test.sh`](../rclone/append-only-test.sh)),
and `../../test/lab/smoke-gateway.sh` for TLS and the probe login. Never put
`--append-only` in an `Environment=` line: the environment form has failed to enforce
before (engine §3.2).

## Certificate renewal

Replace `tls/gateway.*`, then `systemctl restart rclone-gateway`. Whether rclone can
reload a renewed certificate without a restart is **UNCERTAIN** (L-CERT-1); restart until
the lab test says otherwise. The agent listener reads its certificate at start:
`systemctl restart cryo-console` after replacing `tls/agent.*`.

### Optional: `cryobackup-certsync` (an ACME client on the same host)

If an ACME client (certbot, acme.sh, lego) issues the certificates on this host, the
[`certsync/`](certsync/) directory does the copy and the restart for you. It is optional:
nothing else depends on it.

* `cryobackup-certsync` (a POSIX `sh` script) copies the certificate and key for **two host
  names you configure**, the agent listener's and the gateway's, to
  `/etc/cryobackup/tls/agent.{crt,key}` and `gateway.{crt,key}`. Nothing is hard-coded: the
  host names and the ACME client's file layout come from `/etc/cryobackup/certsync.env`
  (start from [`certsync/certsync.env.example`](certsync/certsync.env.example)).
* A pair is installed only when the certificate parses and the key matches it. Files are
  written to a private directory in `tls/` and renamed into place (atomic), mode **0440,
  owner `root:cryobackup`**.
* The matching unit (`cryo-console` for the agent pair, `rclone-gateway` for the gateway
  pair) is restarted **only when its pair changed**; an unchanged run touches nothing.
* It fails loudly: a missing source, a mismatched key, a failed restart or a certificate
  that expires within `CERTSYNC_WARN_DAYS` (default 14, the ACME client has stopped renewing)
  exits 1 and shows in `systemctl --failed`; the other pair is still processed. Exit 2 is a
  configuration error. `CERTSYNC_DRY_RUN=1` reports and changes nothing.

```sh
install -m 0755 certsync/cryobackup-certsync /usr/local/sbin/cryobackup-certsync
install -m 0640 certsync/certsync.env.example /etc/cryobackup/certsync.env   # then edit it
cp certsync/cryobackup-certsync.service certsync/cryobackup-certsync.timer /etc/systemd/system/
systemctl daemon-reload
CERTSYNC_DRY_RUN=1 sh -c 'set -a; . /etc/cryobackup/certsync.env; /usr/local/sbin/cryobackup-certsync'
systemctl enable --now cryobackup-certsync.timer
```

The service runs as root (it reads the ACME client's keys and sets the group) with the
filesystem read-only except `tls/`, and the timer runs it daily with a random delay,
`Persistent=true`. If your ACME client can run a deploy hook, calling
`systemctl start cryobackup-certsync.service` from it makes the copy immediate.

## What these units were not tested on

They were written and reviewed against the architecture, not run: the build host is a
Windows PC without systemd. Run `systemd-analyze verify /etc/systemd/system/*.service`
and `systemd-analyze security <unit>` on the target host first.
