# ADR 0046 - E-mails use the Open Sans stack for host names too

**Date:** 2026-12-30 - **Status:** Accepted (operator, 2026-12-30) - **Decider:** the operator, recorded by the foreman

## Context

[ADR 0045](0045-the-console-is-set-in-open-sans.md) set all text of the console in Open Sans and left the e-mails as they
were. There the host names and the polled time in the top bar still used a monospace stack (Consolas), the look of the
older console ([ADR 0022](0022-mail-takes-the-console-dark-look.md), decision 1: "host names in mono").

## Decision

The alert, the recovery notice, the daily digest and the test message use one font stack for everything:
`'Open Sans','Segoe UI',Arial,sans-serif`. Host names stay semi-bold. The monospace stack is gone from the templates.

This supersedes "host names in mono" in ADR 0022 and "E-mails are not changed" in ADR 0045. The rest of both stands: mail
still loads no font, so a client without Open Sans shows Segoe UI or Arial, and the text parts do not change.
