# ADR-0007: Range reads are verified above Layer 1

**Status:** Accepted — 2026-11-26. Amended by ADR-0018: the cache now serves
range hits unverified too, so Layer 2's check covers cached reads as well.

## Context

`BlockStore.Get` takes an offset and length so that a small read can fetch
only the bytes it needs, pushed down to the provider as an HTTP range request
(ADR-0003). But Layer 1's integrity checks — the block id and each shard's
checksum — cover whole blocks and whole shards. A range read cannot check them
without fetching everything it was trying to avoid.

## Decision

- A **whole-block** Get is always verified: every shard against its checksum,
  the result against the block id. A bad shard is replaced from redundancy and
  queued for repair.
- A **partial-range** Get fetches only the bytes covering the range and is not
  verified by Layer 1. If a fetch fails, it falls back to a verified
  whole-block read.
- **Layer 2 must handle this.** Every frame is AEAD-authenticated; when a frame
  in a range fails authentication, Layer 2 re-reads the whole block, which is
  verified and self-healing.
- `redundancy.Options.VerifyRangeReads` turns every range read into a verified
  whole-block read, for deployments that would rather pay the bandwidth.

## Consequences

- With the cache in place — the normal deployment — this barely arises: the
  cache always fetches whole blocks on a miss and verifies every hit, so Layer 2
  only sees unverified ranges when it runs without a cache.
- A corrupt shard found only by a range read is not queued for repair at that
  moment. The next whole-block read or the scheduled scrub finds it.
- This is a cross-layer contract, recorded in the `BlockStore` documentation,
  and Layer 2 must test it: "frame fails authentication → whole-block re-read".
