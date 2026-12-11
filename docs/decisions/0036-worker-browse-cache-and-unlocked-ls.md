# ADR 0036 - The worker caches browse listings, and the browse `ls` runs without a lock

**Date:** 2026-12-10 - **Status:** Accepted (operator, 2026-12-11) - **Decider:** the operator; drafted by the PL-L worker for the foreman

This ADR narrows, for the restore wizard's browse `ls` only, what [ADR 0031](0031-implementation-rulings-for-the-pilot-slice.md)
section 6 records for production reads: "A read through restic still **writes** to storage: it creates a lock object in the
repository while it runs". ADR 0031 is not edited. Every other production read (snapshots, find, stats, the download's own
`ls` of its selections, dump) keeps restic's lock, and drill mode keeps its own ruling (every run unlocked).

## Context

The console's restore wizard browses a snapshot one folder at a time. Each click is one POST, and the maintain worker runs
`restic ls --json <snapshot> <dir>` for it (`internal/console/maintain/methods.go` `(*Worker).Ls`, `restic.Ls` in
`internal/restic/commands.go`). Measured on production (ticket PL-K):

- **2.94 s per click at p50.** About 74 % of it is the floor every restic process pays to open the repository: rclone
  starts, the key is derived with scrypt, TLS is set up, and the key and config objects are fetched. The console's own
  overhead is about 53 ms.
- **Nothing is cached.** Going back up a folder, or reopening the wizard on the same snapshot, pays the whole cost again.
- **Every click wrote to storage.** A production `ls` ran with `--retry-lock 30s` and took restic's non-exclusive lock: it
  created a lock object under `locks/` and deleted it at the end, and a click that met an exclusive lock (a prune) waited up
  to 30 s before failing `locked`.

A restic snapshot is immutable: while it exists, the listing of (device repository, snapshot id, folder) never changes.

## Decision

1. **A child-list cache in the maintain worker** (`internal/console/maintain/lscache_pl_l.go`). The key is the device, its
   repository (`restic.AdminRepository`, as the worker already builds it), the **full** snapshot id and the folder, cleaned
   with `path.Clean`. The value is every child of the folder, in restic's order, and the snapshot document. A request's
   window (Offset, Limit) is cut from the stored list exactly as from a restic run (Total, Truncated).
2. **Full snapshot ids only.** A snapshot id is compared whole (64 lower-case hex digits), never by prefix. A request that
   names `latest` or a short id never reads the cache: `latest` moves, and a prefix is not an identity. Its listing may fill
   the cache under the full id restic printed for it.
3. **Only complete, successful listings are stored.** restic exited 0, its whole JSON stream decoded, the run was neither
   cancelled nor timed out, and the snapshot id restic printed is a full id equal to a full id requested. An error, a run
   stopped by its caller, the worker's stop or a timeout, and a listing over the per-entry budget are never stored.
4. **Bounds.** At most 1024 listings and 64 MiB, least recently used evicted first. Bytes count every child's name and
   path plus a fixed overhead per child (160 bytes) and per listing (512 bytes): a budget, not an accounting of the heap.
   One listing may take a quarter of the bytes (16 MiB, some 55 000 children at about 300 bytes each); a bigger one is
   answered and not kept. Every entry expires 15 minutes after it was stored. The three numbers are named defaults
   (`DefaultLsCacheEntries`, `DefaultLsCacheBytes`, `DefaultLsCacheTTL`) and fields of the worker's existing tunables struct
   (`maintain.Config.LsCacheEntries`, `LsCacheBytes`, `LsCacheTTL`; zero is the default, negative turns the cache off). No
   environment variable sets them. 1024 folders is far more than a technician opens during one restore, across several
   sessions at once; 64 MiB is small beside what a restic prune takes on the same host; 15 minutes covers going up and down
   a tree and reopening the wizard, and bounds how long a snapshot removed outside this worker can still be browsed.
5. **Single flight.** Identical requests in flight at once (same key as requested, same window) run restic once and share
   its answer and its error. The run belongs to no one caller: it keeps going while any of them waits, and is cancelled when
   the last one goes away; a later identical request then starts a run of its own.
6. **Invalidation.** Every forget or prune run of a device, whatever its outcome and whoever started it (the scheduler's
   retention step or the admin path; `execHeld` is the one place both run), and every purge request (before and after it
   runs) drop the device's listings and bump its generation, so a listing that was being read meanwhile is not stored when
   it finishes.
7. **Drill mode neither reads nor fills the cache.** A drill worker runs restic for every listing.
8. **Memory only.** Nothing is written to disk. The listings are client paths (PHI on a medical client): they live in the
   worker's RAM, go back to the console over the admin-path socket as before, and are never logged. A cache hit logs
   "ls served from cache" with the device id and counts only.
9. **The browse `ls` runs with `--no-lock` and no `--retry-lock`, in every mode** (`Worker.noLockCommon`, as the escrow
   `cat config` already does: `Worker.catConfig`, pinned by `TestP22R2bEscrowCatConfigRunsWithNoLock`; no earlier ADR
   records that choice). A browse writes no lock object and never waits on, or is blocked by,
   another lock. `internal/restic` needs no change: its Kind table has no per-Kind flag list, `Common.Extra` is checked
   against the forbidden-flag list for every builder, and `--no-lock` is not on it (a test pins that).

## What restic 0.19.1 does when a prune removes a pack under an unlocked `ls`

Without a lock, an `ls` is not protected against a prune that runs at the same moment. restic's blobs are content
addressed and authenticated: a blob's id is the SHA-256 of its plaintext and every pack is encrypted with authenticated
encryption, so a read never returns a tree other than the one its id names. When the pack that holds a tree the `ls`
needs is gone, loading it fails, restic prints an error and exits non-zero. It may already have printed the snapshot
line; that is why only exit 0 is stored. Reproducible with the pinned restic 0.19.1 against a local repository (the
deleted packs stand in for a prune):

1. Create a repository with `restic init`, back up a small tree (it yields two packs under `data/`), and note the
   snapshot id.
2. `restic ls --no-cache --no-lock --json latest <dir>` on the intact repository: exit 0, and `locks/` is still empty
   afterwards (no lock object written).
3. Delete both packs under `data/` and run the same command: **exit 1**. restic had already printed the snapshot line on
   stdout (one line), then stderr said `Load(<data/5a7b4368fa>, ...) failed: ... cannot find the file` and the final
   `exit_error` had code 1. No node line was printed. `locks/` stayed empty.

Not measured: the same race against object storage through the rclone backend, where the missing object is reported by
rclone rather than by the local filesystem; the exit code path is the same, the stderr wording (and so the error class)
may differ.

The worker turns that exit into the ordinary `ls` error (`readError`: `restic_failed` with the stderr class, or
`storage_unreachable` for the network, tls and storage classes), nothing is cached, and the operator's next click runs
restic again. A browse that races a prune fails once; it never shows wrong names.

## What it does not do

- No prefetch of sub-folders, and no cache of `latest` lookups.
- No disk cache, and no cache in `cryo-console serve` (it still holds no repository data at all).
- No `--no-lock` for dump, restore, backup, forget, prune, check, snapshots, find, stats, or the download's own `ls` of its
  selections (`lookupSelections`). The one exception is the browse `ls` (Worker.Ls).
- No sharing between worker processes; a restart empties the cache.
- No change to the drill rulings of ADR 0029 and ADR 0031 section 6.

## Consequences

- A repeated folder, going back up, and reopening the wizard on the same snapshot answer in milliseconds instead of about
  3 s. The first visit to a folder costs what it did, minus the lock round trips.
- A browse that races a prune fails with the ordinary error, never wrong data. The operator clicks again.
- Worker memory grows by at most 64 MiB plus the windows of requests in flight.
- PHI stays in worker RAM only, as it already did for the duration of one request; it now stays up to 15 minutes. Nothing
  reaches the disk or the log, so the HIPAA posture of CLAUDE.md is unchanged.
- A snapshot removed by something other than this worker (a `restic forget` run by hand with the admin credential) can
  still be browsed from the cache for up to 15 minutes. The snapshot list itself is not cached, so the wizard stops
  offering it at once; only a folder already open answers from memory.
- An exclusive lock (a prune) no longer delays a browse by up to 30 s.
