# The lab S3 target

`docker compose --profile lab up` starts a throw-away [Versity S3 Gateway](https://github.com/versity/versitygw)
(`s3`) and a one-shot initialiser (`s3-init`, script
[`deploy/compose/s3-init.sh`](../../deploy/compose/s3-init.sh)). It gives the lab the same split
of powers as production: a **gateway** identity that can only append, and an **admin** identity
that can delete. Nothing here protects anything of value; do not reuse the credentials.

The image is built by [`deploy/compose/s3-lab.Dockerfile`](../../deploy/compose/s3-lab.Dockerfile)
from the Go module proxy at the release `VERSITY_VERSION` pins. Why this one, and what it cannot
do: [ADR 0049](../../docs/decisions/0049-lab-s3-versity.md).

## What `s3-init` creates

| object | name | power |
| --- | --- | --- |
| bucket | `$BUCKET` | created if missing, versioning enabled |
| user | `$LAB_GATEWAY_ACCESS_KEY` | `s3:GetObject`, `s3:PutObject` on `$BUCKET/$PREFIX/*`; `s3:ListBucket` for prefix `$PREFIX` and below; `s3:GetBucketLocation`; `s3:DeleteObject` **only** on `$BUCKET/$PREFIX/*/locks/*`. Used by the `[store]` remote of the gateway's rclone file |
| user | `$LAB_ADMIN_ACCESS_KEY` | `s3:*` on the bucket and its objects. Used by the `[admin]` remote of the maintenance worker's file |

Both users get their rights from one bucket policy. Why delete on `locks/` only: restic creates
and removes its own lock files on every run, so a gateway user that could not delete them would
leave stale locks behind (engine §3.4). Every other object (snapshots, packs, indexes, keys,
config) is undeletable by the gateway identity at the storage layer, in addition to rclone's
`--append-only`. With an empty `PREFIX` the resources are `$BUCKET/*` and `$BUCKET/*/locks/*`.
The script is idempotent: run it again (`docker compose --profile lab run --rm s3-init`) and it
converges.

## Check the rules

On the lab host, in `deploy/compose`, with the lab profile up:

```sh
python3 ../../test/lab/s3-rules.py .env
```

It proves the split from both sides: the gateway user adds data and removes its own lock files,
and is refused everything else; the admin user gets an overwritten object back. `--engine` also
runs restic through an append-only rclone (both must be on the PATH). It writes only under
`$PREFIX/rules-<random>` and leaves that there. CI runs it on every change.

## Inspect it

Objects are plain files, so no S3 client is needed:

```sh
docker compose --profile lab exec s3 ls -R /data/buckets/$BUCKET/$PREFIX | head
docker compose --profile lab exec s3 ls -R /data/versions | head      # older versions
```

Look, do not edit: the metadata is in extended attributes.

## Reset

`docker compose --profile lab down -v` deletes the `s3-data` volume and with it the lab bucket.
