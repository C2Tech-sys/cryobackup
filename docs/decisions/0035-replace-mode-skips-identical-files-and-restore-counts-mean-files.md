# ADR 0035 - Replace mode skips files identical to the snapshot, and restore counts mean files

**Date:** 2026-12-07 - **Status:** Proposed (awaiting operator review) - **Decider:** the operator (decision "B", 2026-12-02, during lab step 7); drafted by the foreman

This ADR supersedes, in [ADR 0027](0027-restore-to-the-original-device.md), destination 3's sentence "An existing file in the
selection is replaced by the restored one" and the consequence "Replace mode replaces the whole file", for files whose content
already equals the snapshot's. ADR 0027 is not edited; every other ruling in it stands, including the typed host-name
confirmation, the guards, the held folders and "read-only and system files are never replaced".

## Context

Lab acceptance step 7 (2026-12-02, production console and a Windows Server 2025 lab VM) restored a folder to its original
location in replace mode. One file in it, `report.docx`, was byte-for-byte identical to the snapshot. The agent replaced it
anyway and counted it as restored, because placement sets "replace" for every checked regular file and compares nothing
(`internal/agent/restoreplace/place_windows.go`, `placeFile`). Three things were wrong at once:

- **The console already promised otherwise.** The wizard offers "replace changed files", and the status page says "files that
  already matched are counted as skipped". The lab script expected `report.docx` to be skipped. The code followed ADR 0027;
  the copy did not.
- **Replacing an identical file is not harmless.** A replaced file takes the snapshot's owner and DACL and loses its alternate
  data streams (ADR 0027). Rewriting a file that did not need it changes permissions someone may have fixed since the backup,
  drops streams such as Mark-of-the-Web, and updates timestamps that other tools read.
- **The counts did not mean one thing.** Side-folder mode counted each selected folder as restored or skipped; original
  location mode counted files only. A junction removed from a side folder was shown as "skipped because they already exist".
  For the same run the console said "2 restored / 3 skipped" and the agent log said "restored 2, skipped 2" (the log line is
  written after a side folder is removed and its counts zeroed). An operator cannot trust a number that changes meaning by mode.

The operator chose option B: make replace mode really mean "replace changed files".

## Decision

1. **Replace mode replaces only files whose content differs.** In replace mode, for each existing regular file that passes
   every guard ADR 0027 already requires, the agent first decides whether the destination is identical to the staged
   (restored) file. Identical: the destination is left exactly as it is (content, owner, DACL, attributes, alternate data
   streams, timestamps) and the staged copy is deleted with the rest of staging. Different: it is replaced as ADR 0027
   describes. Keep mode and side-folder mode do not change.
2. **Identical means same size and same bytes.** The agent compares sizes first (different size: different). Equal sizes:
   it reads both files through handles it opens itself, without following links, and compares their content (streamed,
   bounded memory; a SHA-256 of each stream, or a direct byte comparison). Timestamps are not used: an equal last-write time
   does not prove equal content, and a different one does not prove a change. Only the unnamed data stream is compared.
3. **Metadata-only differences do not cause a replace.** A file with the snapshot's content but a different owner, DACL,
   attributes or extra streams is identical by Decision 2 and is left alone. Replace mode restores content; it is not a
   permissions repair. The wizard says so in one line.
4. **When the comparison cannot be made, the agent behaves as before.** If the destination cannot be opened or read for the
   comparison (sharing violation, access denied, I/O error), the agent goes on to the replace exactly as ADR 0027 does today,
   and that path counts it (locked: an error; read-only or system: `access_denied`). No new failure mode is added, and a file
   is never reported identical unless the bytes were compared.
5. **Restore counts mean files, in every mode.** "Restored" and "skipped" count regular files only. A folder is never counted
   as restored or skipped (a folder the agent creates is how a file gets placed, not a result). Links, junctions and mount
   points are not files and are not restored (ADR 0027); they are counted separately as "not restored (link)".
6. **Skips carry a reason.** The run report sends the skipped count split by reason, so the console can say what happened:
   `exists` (keep mode left an existing file), `identical` (replace mode found the same content), `link` (a link, junction or
   mount point not restored). The total stays in `files_skipped` for older consoles; the split is an additive field.
   An older agent sends no split: the console then shows the total with neutral wording ("skipped") and claims no reason.
7. **One source for the numbers.** The agent's log line and the run report give the same counts for the same run. When a
   side folder is removed because the restore failed, both say so the same way.
8. **The wizard and the status page use these words.** Replace mode is "Replace changed files"; the typed host-name
   confirmation stays. Results read like "3 restored · 1 already identical · 2 kept (already there) · 1 link not restored",
   showing only the parts that are non-zero.

## Consequences

- An identical file costs one extra read of the destination and one of the staged copy. For the pilot's file-level restores
  this is small next to the download from storage; a very large identical file is read twice instead of rewritten once.
  Placement time is still bounded by the existing timeouts.
- Replace mode no longer repairs permissions or streams on files whose content is unchanged. An operator who wants the
  snapshot's permissions back restores to the side folder and copies, or replaces the file by hand. This is stated in the
  wizard and in `docs/runbooks/restore.md`.
- The counts shown for earlier runs keep their old meaning (side-folder runs included folders). New runs use files only.
- The wire change is additive (a per-reason skip split next to the existing totals); mixed agent and console versions keep
  working, with neutral wording when the split is absent.
- Lab step 7 of `docs/lab/p22-acceptance.md` becomes correct as written (`report.docx` skipped). The lab rerun for this ADR:
  replace mode with one identical file, one changed file, one file whose DACL differs but content does not, one locked file;
  side folder with a junction in the selection; check the console and the agent log agree.

## Alternatives considered

- **Keep ADR 0027 and fix the copy** (option A: say "replace existing files" everywhere). Honest, but it keeps rewriting
  identical files and resetting their permissions and streams, which is the harm above. Rejected by the operator.
- **Compare size and last-write time only** (what many copy tools do). Faster, but it can skip a file whose content changed
  while its timestamp was preserved, and then the restore silently did not restore it. A backup product must not guess here.
- **Compare a stored hash from the snapshot.** restic's snapshot holds content chunk ids, not a whole-file hash, and placement
  reads no repository (ADR 0027). Reading the staged file restic already wrote is simpler and exact.
