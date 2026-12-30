// Package maintain is `cryo-console maintain`: the server-side worker that holds
// the storage admin credential and runs restic against the device repositories on
// behalf of a console that holds neither. It implements the admin-path Backend
// (internal/console/adminpath) over the pinned restic and its rclone: backend, and
// runs the maintenance scheduler. Ticket P1-T6; architecture §7.1 to §7.5.
//
// The engine is restic. This package orchestrates it: it builds command lines
// with internal/restic, starts the process through one runner, and decodes the
// output with the same package. It never reimplements anything restic does.
//
// # What the worker holds, and why (architecture DH1, §8.1)
//
// The web-facing process (`cryo-console serve`) holds no storage credential and no
// repository password beyond one request. Everything that needs either runs here:
//
//   - the storage ADMIN credential, in a mounted rclone.conf (the [admin] remote)
//     that rclone reads. This process never reads it into memory; it only passes
//     RCLONE_CONFIG to the children.
//   - the master key, behind a KeyUnwrapper. The worker asks for a device's
//     repository password per call, passes it to restic through the environment
//     (restic.Env, never argv) and drops the reference when the call ends. Go
//     strings are immutable, so the password cannot be overwritten in place; it is
//     released, not wiped. The child's environment block lives as long as the child.
//   - the database (rw), shared with serve under SQLite's one-writer-per-process
//     discipline.
//
// The admin path is a second, non-append-only path to the storage, never exposed to
// clients (engine §3.4). The gateway (rclone serve restic --append-only) is the
// client path and holds a different credential.
//
// # KeyUnwrapper
//
// KeyUnwrapper is the seam to the master key. The real implementation is
// internal/console/escrow (escrow.Keys, ticket P1-T5); the console's cli
// package wires it (cli.MaintainKeys, the KeyUnwrapperFactory it passes to
// Run), and Main without a factory (DefaultKeyUnwrapper nil) refuses to start
// (ExitUsage). Tests use a fake. This package also imports escrow itself, for
// the self-backup only (selfbackup_keys.go, ADR 0029): escrow.LoadMasterKey
// when the KeyUnwrapper does not derive the self-backup password, and
// escrow.Keys to unwrap one key from a restored copy of the database. escrow
// imports store and never maintain, so there is no cycle.
//
// # The admin-path methods
//
// Worker implements adminpath.Backend. For every device call the worker loads the
// device and its customer (an unknown id is not_found; a customer-held key,
// architecture DH22, is custody_customer_held, before any key is requested),
// unwraps the repository password, builds restic.Env with
// restic.AdminRepository(remote, bucket, prefix, device id) and the no-cache form
// (restic.Env.NoCache), adds --no-cache and restic.AdminOptions(rclone program,
// false) to Common.Extra, runs the command
// under the per-method timeout and a concurrency cap, and translates the exit code
// with restic.Map:
//
//	method      restic                         result / error
//	ping        -                              version, uptime, master key loaded, last storage probe
//	init        init --json, then cat config   idempotent (below)
//	cat_config  cat config                     restic.Config
//	ls          ls --json <snap> <dir>         one level; "/" lists the roots; the Offset/Limit window, Total, Truncated; --no-lock, browse cache (ADR 0036)
//	find        find --json                    capped over all snapshots
//	snapshots   snapshots --json               every snapshot of the device repository
//	dump        ls, dump or dump -a tar        one zip streamed over the socket; nothing on disk (ADR 0008, 0028)
//	stats       stats --json --mode <mode>     raw-data feeds usage_samples; debug is not offered
//	unlock      unlock [--remove-all]          RemoveAll only with Quiesced; recorded as a run
//	forget      forget --json [--dry-run] ...  guarded: dry run, safety guard, real forget (retention.go); never --prune
//	prune       prune [--max-unused ...]       no JSON: numbers by restic.ParsePruneText; recorded as a run
//	check       check --json                   structure only; num_errors or broken packs make it failed; recorded
//	purge_repo  rclone size, purge, lsjson     ADR 0019: deletes a retired device's whole prefix (below); no restic, no key
//
// Read-only calls turn a failed run into an *adminpath.Error: exit 10 repo_missing,
// 12 wrong_password, 11 locked, network, tls and storage classes
// storage_unreachable, anything else restic_failed with the path-free class, a
// timeout timeout. Init, Unlock, Forget, Prune and Check return results instead
// (a restic run that reached an exit code is a result): the ResultMeta carries the
// exit code and the restic.Map outcome, and exit 11 is "deferred", never an error.
// A forget the safety guard refuses is a result with Outcome failed and
// ErrorClass guard_refused, and nothing was removed. In drill mode the Worker
// itself refuses forget, prune and check (drill.go refuses them on the socket).
//
// Init is idempotent (architecture DH17). If `restic init` fails, the worker runs
// `cat config`: success means the repository exists and the key verifies, and the
// result is success with Created false and the existing repository id. A wrong key
// on an existing repository is a result with ErrorClass wrong_password. Any other
// failure is the init run's own outcome.
//
// Ls always passes a directory to restic ("/" for the snapshot roots; without one
// restic 0.19.1 walks the whole snapshot, architecture §13.3) and drops the
// directory's own node, which restic prints before the children, so Nodes are the
// children of Dir. restic has no paging, so the worker reads the whole stream and
// keeps only the window Offset..Offset+Limit (Limit at most adminpath.MaxLsLimit),
// counting every child into Total. The browse ls runs with --no-lock and no
// --retry-lock in every mode (ADR 0036): it writes no lock object and never waits
// on another run's lock; if a prune removes a pack it needs, restic fails and the
// failure is the ordinary ls error, never wrong names. A production worker keeps
// the complete, successful listings of snapshots named by their full id in memory
// (lscache_pl_l.go): at most Config.LsCacheEntries (1024) listings and
// LsCacheBytes (64 MiB), least recently used evicted first, each for LsCacheTTL
// (15 minutes); identical requests in flight share one restic run, error
// included; a forget or prune run of a device and any purge request drop its
// listings; a drill worker neither reads nor fills it. Nothing of it reaches the
// disk, and the log gets counts only. The download's own ls of its selections
// keeps the repository's lock protocol.
//
// Dump (dump.go, dump_multi.go; ADR 0028) streams one path or up to 50 as ONE
// zip, and a single path is built exactly as a list of one. It first lists each
// selection's parent (`ls`), because restic 0.19.1 writes an archive only for a
// directory: `dump` of a single file writes the file's raw bytes whatever -a
// says (verified live; engine §1.13 and architecture DH27 assumed an archive).
// A file is `dump <snap> <file>`, its raw bytes wrapped on the fly into one zip
// entry; a folder is `dump -a tar <snap> <folder>`, read with archive/tar and
// written entry by entry into the same zip, named relative to the selected
// item's parent. restic's own `-a zip` is not used: it writes a link's target
// as the content of a file. Links, junctions and other special entries are left
// out and counted (CRYOBACKUP-SKIPPED.txt and DumpResult.Skipped, never names),
// and an entry name that could escape its folder, or that Windows would extract
// under another name, refuses the whole download. The zip's central directory
// is written only after every restic run exited 0, so a failed download never
// ends in a readable zip. restic writes to its stdout (no --target), and the
// worker re-encodes the pipe to the admin-path socket as it arrives (ADR 0008:
// restores stream, they are never staged); a file that is itself a zip (a
// .docx) is never mistaken for the archive. A failed write (the console or the
// technician went away) cancels restic at once; a restic that sends no byte for
// DumpIdleLimit is stopped, and a background `restic unlock` (stale locks only,
// recorded as a run with trigger schedule) removes the lock it left; Drain
// waits for that at shutdown (see "Shutdown" below). A download that the
// worker's own stop ended (restic exit 130, or a restic failure classed from
// stderr once the worker is stopping) fails with admin-path code unavailable and
// no class, never the storage class of a dying restic's stderr: the console
// records the code, and neither the log nor the last storage result Ping reports
// says anything about the storage for it (a failure while the worker is not
// stopping is logged and noted as before). A download Drain cut is that same
// error, built by the worker. The same exit 130 is code unavailable for every
// read-only call (readError), so a probe killed by a stop is "not checked", not
// a storage failure. A browse ls, a download's lookup ls and the idle watchdog's
// background unlock that fail while the worker is stopping are treated the same
// way: no "could not reach the storage" line and no change to the last storage
// result (stopmask_pl_l.go). No file is created anywhere, not even briefly. A
// stream holds its restic slot for as long as the browser takes, so streams
// have their own budget below the worker's total (Config.MaxStreams,
// CRYO_MAINTAIN_MAX_STREAMS, default 2 of 4): one over it is refused at once
// with the admin-path code busy, never queued, so browse, snapshots, size
// sampling, prune and check always keep slots. The self-backup, the other long
// holder, never takes a stream token and runs only while the slots leave one
// for it and at least one more (selfbackup.go, selfSlotRoom; job row no_slot
// otherwise). That remaining slot is shared, first come, by the device
// maintenance, browse, snapshots, the storage probe, escrow verify and purge:
// nothing reserves it for any one of them. The console cuts a stream that
// is too slow (restores.Service.MinRateBytes / MinRateWindow) or whose first
// byte does not come (restores.Service.FirstByteTimeout); either cancels the
// request, which cancels the restic run and frees its slot.
//
// # Shutdown (Drain) and the start-up unlock
//
// Loop sets Worker.stopping when its context is done. A second goroutine waits
// on the same context to shut the admin-path server down, and nothing orders
// the two. A download that ends in an error after stopping is set is noted as
// cut (dumpEnd); one still in flight when Drain begins is stopped and noted by
// Drain itself (stopDumps); one that ended in an error before either has left
// its lock to the start-up unlock below. Once the server has shut down,
// adminpath.Serve calls Drain (dump_multi.go) with a context that ends after its
// drain grace. Drain does, in this order:
//
//  1. refuses new background work (goBackground returns false from now on);
//  2. cancels every download in flight (stopDumps, cause errShutdown); restic is
//     interrupted, or killed where Windows cannot interrupt it;
//  3. waits for the background work until its context ends, then cancels it and
//     waits at most closeTimeout (10 s) more for it to record its run as
//     interrupted;
//  4. unlockCutDumps: waits for each stopped download to end, together at most
//     shutdownStopWait (runnerWaitDelay + 2 s = 12 s), then runs `restic unlock`
//     (stale locks only, never --remove-all) for the repository of every device
//     whose download the shutdown cut (those it stopped in step 2, and those
//     that ended in an error after Loop set stopping), all devices in parallel
//     under one bound, shutdownUnlockBound (20 s). Each unlock is a console run,
//     trigger schedule. Drill mode runs every read without a lock and does none.
//     An unlock that fails or runs out of time is logged (class
//     dump_shutdown_unlock); the scheduler's 3-deferral unlock removes the lock
//     later.
//
// A download that completed, or failed before the shutdown began, is not
// unlocked at shutdown. The unit's stop timeout is systemd's default 90 s,
// which these bounds fit under.
//
// A worker that did not get to do that (kill, power cut) is covered at the next
// start. Loop calls unlockInterruptedDumps before its first pass (not in drill
// mode): after interruptedDumpDelay (30 s, so that the console has recorded the
// failure of a worker restarted within a second) it reads the restore_requests
// rows of mode download_zip with an error class and a finished_at since the
// previous scheduler pass began (minus TickEvery; when the job state has no start
// time but a finish time, since that finish time minus TickEvery; the last 24
// hours when no pass was recorded), takes the devices of those rows, at most interruptedDumpDevices
// (16) in id order, and runs `restic unlock` (stale locks only) for each, one
// after another, in the background, each as a console run with trigger
// schedule. The delay and the unlocks end with Loop's context as well as with
// Drain's, and Drain waits for them while they run. A download that failed for
// another reason leaves no lock, and its unlock removes nothing.
//
// # purge_repo: the one delete outside restic (ADR 0019)
//
// PurgeRepo (purge_adr19.go, adminpath.RepoPurger) deletes the storage prefix
// <bucket>/<prefix>/<device id> of a retired device with rclone and the admin
// credential. The location is built from Config.Remote, Config.Bucket,
// Config.Prefix and the device id only; the request carries nothing else.
// Before any process starts, the worker refuses (PurgeRefusedError, nothing run)
// unless the device id is a canonical ULID, the bucket and the prefix are both
// non-empty and every segment is clean (no "..", ".", empty segment, wildcard,
// control character, backslash or colon), the location equals the repository
// restic.AdminRepository gives restic for the device, the device exists, is
// retired and is marked for purge (devices.purge_requested_at: ADR 0019 marks
// first and touches storage second; reason not_requested otherwise), and its
// devices.repo_path is <prefix>/<device id>/ (a mismatch would purge an empty
// place and report success while the data stays). It then claims the device in
// memory (a second purge of the same device in this worker is refused as
// locked, with or without a maintenance_schedule row: one worker process holds
// the admin credential) and takes the per-device maintenance lease
// (maintenance_schedule.lease_*) under a holder of its own, so neither the
// scheduler nor a second purge runs on the device meanwhile (adminpath code
// locked otherwise), and runs four rclone children through the runner, each
// under a concurrency slot and a timeout:
//
//	rclone lsjson --dirs-only --no-modtime --no-mimetype -- <parent>  the parent <remote>:<bucket>/<prefix> must list the probe directory
//	rclone size --json -- <loc>                                        measure (exit 3: the prefix does not exist, zeros)
//	rclone purge -- <loc>                                              only when the measurement found objects
//	rclone lsjson -R --files-only --no-modtime --no-mimetype -- <loc>  what is left, counted as it streams; no name kept
//
// The parent listing must show positive evidence that the location is the
// fleet's: the directory of the storage probe repository (adminpath.ProbeRepoID,
// ADR 0017), which lives under the same <bucket>/<prefix> as every device. A
// parent that is not found (exit 3), lists as empty (a bucket store may answer
// a prefix that does not exist that way, with exit 0) or lists no probe
// directory is storage_unreachable with class storage, logged with the entry
// count and no name; a parent listing that fails is classified like any rclone
// step. In every such case nothing else runs, because under a wrong parent the
// device prefix would be "not found" too and read as zeros while the data stays
// elsewhere. A console whose storage probe has never created its repository
// therefore cannot purge until it has. Only under a parent that lists the probe
// is a device prefix that does not exist success with zeros, so the console can
// retry until it succeeds. The whole call, waits for a slot included, runs
// under a deadline (purgeDeadline, 110 minutes) below the lease (2 hours) and
// below the admin-path client's timeout; reaching it is adminpath code
// timeout. Objects still listed after the purge are a result with
// RemainingObjects above zero and an ErrorClass (logged as a warning), never a
// quiet success: the console deletes the device record only on zero. A failed
// rclone run is an *adminpath.Error by its stderr class (storage_unreachable
// for network, tls and storage, restic_failed otherwise). rclone gets the
// worker's minimal environment (no RESTIC_* entry, no key: a customer-held
// device is purged like any other); its command line, the remote, the bucket,
// the prefix and object names are never logged.
//
// # No repository data on disk (ADR 0008)
//
// Every restic call runs with --no-cache, so no index, snapshot or pack copy is
// kept between runs. restic's and rclone's temp files (TMPDIR, RCLONE_TEMP_DIR;
// TEMP/TMP on Windows) and rclone's cache (RCLONE_CACHE_DIR) live under
// Config.ScratchDir, which must be a tmpfs: New creates it 0700, empties its tmp
// and rclone subdirectories, and logs a warning (class scratch_not_tmpfs) when it
// is on a disk filesystem. The worker has no persistent state directory: its
// bookkeeping is in the database and in memory.
//
// # Runs (architecture §7.5)
//
// The kinds that are runs (forget, prune, check, unlock) get a runs row with
// origin console: Unlock does in v0 (trigger manual for the RPC, schedule for the
// scheduler's step 2 and for the stale-lock cleanups after a stalled dump, a
// download cut by shutdown and a download that failed before the start, which
// no operator asked for). Read-only calls and init are not runs. A run that was
// opened is always closed, with outcome interrupted when the process never
// finished.
//
// # The scheduler (architecture §7.3)
//
// Loop serves the socket (adminpath.Serve over the Worker) and calls RunOnce every
// Config.TickEvery. RunOnce takes the maintenance-scheduler job lease, applies
//
//	step 0  applicability: maintenance enabled, device not retired, enrollment
//	        confirmed, escrowed custody (customer-held devices have no server-side
//	        maintenance)
//	step 1  pre-flight: skip a device whose latest heartbeat says running or that
//	        has an open backup run; retry 15 to 60 minutes later, jittered per device
//	step 2  lock handling: exit 11 is a deferral (deferred_count, last_deferred_at),
//	        never a failure; after 3 consecutive deferrals `restic unlock` (stale
//	        locks only) runs and is recorded
//	step 8  usage refresh: stats --mode raw-data into usage_samples, one row per
//	        device per hour bucket, when Config.UsageInterval has passed
//	        (a run that times out is tried again after 15 to 60 minutes;
//	        the job stays "error" until a run ends in time)
//
// and, before those steps, an escrow phase (M2-FIX-B1, ADR 0014): a candidate
// whose active escrowed key has never been verified (verified_at NULL, a device
// enrolled before enrollment recorded the verification) gets one `cat config`
// with that key, retried at most hourly. Success sets verified_at; wrong_password
// or repo_missing is recorded as last_verify_error_class; any other failure
// records only the attempt. The phase starts at most 5 checks per pass,
// never-attempted keys first, and none after 2 minutes, so it ends well inside
// the scheduler lease. It is not the 30-day recheck, which is M5's;
//
// and records the pass with store.RecordJobRun (job_state, which banner C07 reads).
// Because C07 reads job_state, ONLY the lease holder writes it: a process that does
// not get the lease logs the skip locally, returns CycleReport.Skipped and writes no
// row, so it can neither refresh last_finished_at nor overwrite the holder's "error"
// status (fail loudly: a failing scheduler must not look alive because a standby ran).
// Step 0 is one predicate (store.MaintainableWhere): the candidate query, the
// session every forget, prune and check opens (scheduler and admin-path RPC; a
// device that fails it is refused with adminpath not_applicable before any restic
// call) and the state engine's facts all use it. The RPC also takes the
// per-device lease (busy when held). The scheduled step re-reads it after its
// lease and before each destructive operation, and starts an operation only while
// a restic slot would stay free for other work.
//
// Forget, prune and check that are due are counted (CycleReport.RetentionDue) and
// NOT run by the pass: the retention step (RetentionStep, retention.go, ADR 0034)
// runs them beside the pass, as the self-backup runs, because one prune can take
// longer than the 30 minutes after which C07 calls the scheduler stopped. Loop
// starts one retention step per tick when none is running in the process; it takes
// the due devices of step 0 in id order, at most retentionDevicesPerStep of them
// and none after retentionStepBudget, applies step 1 and a per-device lease of its
// own holder (renewed while an operation runs), and runs, holding one restic slot:
// forget --dry-run, the safety guard (refuses a removal above 50 percent, of every
// snapshot, of a group's newest snapshot, or a newest snapshot from the future),
// the real forget, prune and check when due, and a stale-lock unlock when a run may
// have left a lock. Each operation is one runs row and its maintenance_schedule
// columns. `maintain --once` does not run the retention step. A device whose usage refresh failed makes the job's status
// "error" with the dominant path-free class: no data is an alarm, not a quiet pass.
// The store has no methods for the scheduler's reads and the usage upsert, so
// loop.go runs that SQL through store.Read and store.Write.
//
// # Logging
//
// The worker logs through internal/logx (it never names the standard library's
// structured-logging package; a repository test enforces that). Its call sites
// build attributes with the typed constructors only, through the helpers of
// log.go: device id, request id, kind, method, exit code, class, outcome, counts
// and elapsed time. A value that is not a short token is logged as "invalid", and
// logx's handler rewrites anything path-shaped behind that. No restic text line,
// no path and no ls, find or dump payload is ever logged; error text from restic
// never reaches this package (the decoders drop it).
//
// # Starting and pinning
//
// New refuses to start unless the restic binary hashes to Config.ResticSHA256 (when
// set) and `restic version --json` reports PinnedResticVersion. The children get a
// minimal environment (PATH, SystemRoot on Windows, RCLONE_CONFIG, TMPDIR,
// RCLONE_TEMP_DIR and RCLONE_CACHE_DIR in the scratch space, and the RESTIC_*
// entries of restic.Env): never the parent's
// full environment. restic splits the rclone.program option like a shell command
// line, so Config.RcloneProgram is written with forward slashes and may hold no
// whitespace or quotes.
//
// # Main
//
// Main is `cryo-console maintain`: flags --config, --loop, --once, --socket; exit
// codes ExitOK, ExitFailed, ExitUsage. The console config schema is owned by
// P1-T5; Main reads only db_path, master_key_path and adminpath_socket from it
// (each overridable as CRYO_<KEY>) and takes the worker's
// own settings from CRYO_MAINTAIN_* environment variables (see Main).
//
// # Tests
//
//	go test -count=1 ./internal/console/maintain
//
// runs everything that needs no binaries: the worker against a fake restic (this
// test binary, copied under another name, replaying internal/restic/testdata
// fixtures), the scheduler against a fixtures-seeded store, and structural checks of
// the deployment files (compose, Dockerfiles, units, scripts) in ../../../deploy.
// Two live tests need the pinned binaries and a loopback network; they are skipped
// unless both variables are set:
//
//	CRYO_RESTIC=<restic 0.19.1> CRYO_RCLONE=<rclone 1.75.1> \
//	  go test -count=1 -run Live -v ./internal/console/maintain
//
// TestLiveAdminPathLocal runs the worker through the real rclone: backend over a
// local directory (an alias remote in a temporary rclone.conf; no S3). The
// agent's backup is a direct restic run. TestLiveAppendOnlyGateway starts
// `rclone serve restic --append-only --private-repos` with an htpasswd rendered by
// internal/console/gateway and proves L-APPEND-1 (forget, forget --prune, rewrite
// --forget, key remove and key passwd refused with 403; backup, snapshots and
// unlock succeed; a second login gets 403 on the first login's repository), runs
// deploy/rclone/append-only-test.sh against it (must pass) and against a gateway
// without --append-only (must fail). TestLiveSmokeGatewayScript runs
// test/lab/smoke-gateway.sh against a TLS gateway. TestLivePurgeRepoLocalADR19
// purges a retired device's repository from a throwaway local directory and
// proves its siblings untouched. The race detector needs cgo and
// runs in CI.
package maintain
