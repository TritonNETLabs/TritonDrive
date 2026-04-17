# ADR-0005: Layer 1 keeps its own placement database

**Status:** Accepted — 2026-11-26. The object naming below is superseded by ADR-0008 (pool-prefixed, self-describing names).

## Context

Placement — which backend holds which shard of a block — is recorded, not
recomputed (see `redundancy.Placement`). The record has to live somewhere
durable: lose it and every block is a set of anonymous objects scattered
across provider accounts.

The original sketch put placement records in the Layer 3 metadata store,
next to the namespace. That would make Layer 1 call upward into Layer 3,
breaking the rule that each layer talks only to the one below, and it would
make Layer 1 impossible to build and test before Layer 3 exists.

## Decision

Layer 1 owns a separate SQLite database, `placements.db`, behind the
`redundancy.PlacementStore` interface. It records, per block: size, profile,
encoding (scheme, data and parity shard counts, shard size), and per shard:
backend, object name, SHA-256 checksum, and whether it is missing.

Alongside it:

- **Shard checksums.** Reed-Solomon can rebuild an erasure but cannot tell a
  corrupt shard from a good one. Checking every shard against its recorded
  checksum turns silent corruption into an erasure.
- **Deterministic object names** — `<block id hex>.<shard index>`. A retried
  write overwrites instead of duplicating, and the sweeper can recognise
  objects that belong to Layer 1 and never touch anything else.
- **Placement written last.** Shards first, then the record. A crash leaves
  unreferenced shards, never a record that points at missing data.
- **A sweeper** deletes unreferenced shards older than a grace period,
  re-checking each one under the block's lock before deleting it.

## Consequences

- Two databases to back up, not one: losing `placements.db` loses access to
  all data even though every byte is still in the providers. (ADR-0008 since
  snapshots it into the pool and makes it rebuildable from a listing.)
- Layer 3 still records which blocks make up a file. The two stores agree
  because Layer 1 writes its record before acknowledging a Put, and Layer 3
  writes its record after the Put is acknowledged.
- The interface leaves room for a Postgres implementation if a second node
  ever needs shared placement state.
