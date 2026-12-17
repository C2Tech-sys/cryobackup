# ADR 0038 - An interrupted backup is an Event Log warning (1013)

**Date:** 2026-12-17 · **Status:** Accepted · **Decider:** operator (asked for the fix; the id and level are the implementer's choice)

## Context

The agent writes an Event Log entry when a backup finishes (1010), fails (1011) or is deferred (1012). A backup that a service
stop, a shutdown or a power cut ended wrote nothing: an RMM that watches the Event Log saw only "the agent stopped" (1003), or
nothing at all after a power cut. A restore in the same situation writes 1021.

## Decision

1. A backup that ended because the agent stopped, or that the next start finds open and closes, writes **1013, warning**:
   "backup interrupted", with how it ended and no path.
2. It is a warning, not an error. The run is tried again by the normal schedule and catch-up, and a laptop that shuts down during
   a backup is ordinary. An RMM that wants only failures keeps watching 1011.
3. One interrupted run writes one 1013. The process that closes the run in the journal writes the event: the stopping agent when
   it could close the run, otherwise the next start.
4. A backup that was cancelled (by the console or by the agent's own rules) still writes no event: somebody asked for it, and the
   run record says so. The one exception follows from point 3: when the journal could not take that end, the run is on record as
   abandoned, and the next start writes 1013 for it (see Consequences).

## Consequences

- RMM rules that match 1010 to 1012 are unaffected. A rule for 1013 is optional.
- The event follows the journal. When the journal could not take the end of a backup that was cancelled or failed (a disk error),
  the next start finds the run open, records it as abandoned and writes 1013 for it, after the 1011 of a failed one.
- The message table, the id list and the documentation table change together (`deploy/windows/README.md`).
