# ADR 0047 - The customer page opens on the customer's devices

**Date:** 2026-12-31 - **Status:** Accepted (operator, 2026-12-31) - **Decider:** the operator, recorded by the foreman

## Context

A click on a customer opened the Overview tab: facts, contacts and a short list of devices that need attention. The operator
goes to a customer to find a device, so nearly every visit cost a second click on the Devices tab.

## Decision

- The Overview and Devices tabs are one tab, **Devices**, and it is the first thing a customer link opens. From the top: an
  open alarm of the customer, the device table with its search and filters, then the facts and the contacts.
- The "Needs attention" list is gone. The table lists the same devices worst first.
- "Delete customer" (owner only, [ADR 0019](0019-purge-of-retired-devices-and-customers.md)) is on the Settings tab.
- `/customers/{id}` and `/customers/{id}/devices` serve the same page, so old links keep working. The second stays the address
  of the table's filters and sort.

## Consequences

- The facts sit under the table, so at a customer with many devices they take a scroll.
- The answer of a refused delete or purge is shown on the Settings tab.
