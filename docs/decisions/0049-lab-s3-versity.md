# ADR 0049 - Versity S3 Gateway as the lab S3 target

**Date:** 2027-01-01 - **Status:** Accepted (operator, 2027-01-01) - **Decider:** the operator, recorded by the foreman

Replaces MinIO in the compose profile `lab`. Production storage is not affected.

## Decision

- The `lab` profile runs [Versity S3 Gateway](https://github.com/versity/versitygw) (Apache-2.0) with its `posix`
  backend and a versioning directory, instead of MinIO.
- It is built from the Go module proxy at a pinned release (`v1.12.0` at the time of writing), as the MinIO image is today.
- The setup script creates the same bucket, versioning, gateway user and admin user. `mc` goes away with MinIO.

## Why

MinIO's community edition is archived upstream and gets no security fixes, which breaks the project's rule to build on
supported releases. The lab target must still have bucket versioning and per-user rules, because those are what the lab
is there to test.

- **Versity S3 Gateway:** maintained (1.12.0 is from 2026-12-07), one Go binary, has both.
- **SeaweedFS:** the fallback. Not tried, because Versity passed.
- **Garage:** has no bucket versioning.

## What was tested

Version 1.12.0 built with Go 1.27.5, on a lab VM, over plain HTTP on loopback. All 42 checks passed:

- The gateway policy of `minio-init.sh` works, including the `s3:prefix` condition and `s3:DeleteObject` on `*/locks/*` only.
- The gateway user cannot delete backup data (singly or in bulk), delete any version, turn versioning off, or change the
  policy. The bare prefix answers 404, which rclone needs.
- An overwritten object can be read back with the admin user.
- restic 0.19.1 through `rclone serve restic --append-only` (1.75.1): init, two backups with 128 MiB packs, `check --read-data`
  and a restore. `forget` is refused there, and works with `prune` as the admin user.
- Users, policy and versions survive a restart.

`test/lab/s3-rules.py` keeps these checks, and CI runs it against the compose lab on every change.

Not tested: TLS, Object Lock, and power loss (`--fsync` is off by default).

## Consequences

- Permissions become one bucket policy that names both users, instead of one policy per user. At a provider with
  per-user policies, `s3-init.sh` stays usable as a template without its `Principal` lines.
- Lifecycle rules are not supported (`501 NotImplemented`). The lab never turned one on, but the expiry of old versions
  that production may use can no longer be tried there.
- Existing lab volumes are not carried over: the lab bucket starts empty.
- User creation still puts the throw-away lab secrets on a short-lived command line, as `mc` does.
