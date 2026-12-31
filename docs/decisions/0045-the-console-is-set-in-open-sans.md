# ADR 0045 - The console is set in Open Sans; the monospace face is for code only

**Date:** 2026-12-30 - **Status:** Accepted (operator, 2026-12-30) - **Decider:** the operator, recorded by the foreman

## Context

[ADR 0023](0023-console-fonts-set-d.md) gave the console three faces: Josefin Sans for the display roles, Open Sans
for the body and JetBrains Mono for "data". Data had come to mean most of the small text: descriptions and notes,
dates, counts, table headers, section labels, hostnames, addresses, paths and versions. On pages such as Releases
whole sentences were monospace beside pages set in Open Sans, which read as a leftover of an older design.

## Decision

1. **Everything a person reads is Open Sans**, on every page: sentences, dates, counts, table headers, labels,
   hostnames, addresses, paths, versions, form fields and inline `code` (semi-bold there). Digits keep equal width
   everywhere (`tabular-nums`), so columns align and a number that changes in place does not jitter.
2. **JetBrains Mono draws only what is copied or typed character by character:** the `pre` blocks (commands, keys,
   tokens, hashes, the caret under a cron field), the recovery codes and every field that takes a code (one-time or
   recovery, at sign-in, restore and purge). The plain-text preview of an e-mail is prose and is Open Sans. There `0` and `O`,
   `1`, `l` and `I` must not be mistaken for each other. The caret line needs a fixed width to point at its column.
3. JetBrains Mono stays second in the other two stacks as the symbol fallback (ADR 0023, decision 4), so its files stay.
4. The classes `meta-mono` and `label-mono` are now `meta-text` and `label-text`, and the class `mono` is gone.

A browser test fails when an element outside those blocks uses the monospace face, or when the style of one of them does
not; a second test reads the templates and fails when a field that takes a code does not carry that style.

This supersedes ADR 0023 where it gives JetBrains Mono the data role. The other decisions there stand. E-mails are
not changed.

## Consequences

- Hostnames that differ only in `0`/`O` or `1`/`l` are harder to tell apart in a list than before.
- Lower-case text and digits are narrower in Open Sans than in JetBrains Mono at the same size, so most small text needs
  less room. Words of wide capitals (a hostname such as WORKSTATION-WWW) and the date fields are a little wider.
