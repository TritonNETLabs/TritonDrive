# ADR-0001: Record architecture decisions

**Status:** Accepted — 2026-09-18

## Context

TritonDrive replaces an earlier Node.js application. Several decisions made
during its design were expensive to rediscover, because the reasoning lived in
conversation rather than in the repository.

## Decision

Significant architectural decisions are recorded here as short, numbered,
immutable documents. A decision that turns out to be wrong is superseded by a
new record rather than edited.

Worth a record: anything that is hard to reverse, constrains later choices, or
would otherwise be re-litigated. Not worth one: library picks that can be
swapped in an afternoon.

## Consequences

A new contributor can read `docs/architecture/adr/` in order and understand not
just what the system does, but why the alternatives were rejected.
