# ADR-0004: The local cache stores ciphertext

**Status:** Accepted — 2026-09-18. Amended by ADR-0018: only whole-block hits
are verified; a hit for part of a block is left to Layer 2, like any range
read.

## Context

Layer 1c caches blocks on local disk to avoid network round trips and parity
reconstruction. It could cache plaintext (fastest reads) or ciphertext.

## Decision

Cache encrypted blocks. The cache sits above the redundancy layer and below
the crypto layer, holding blocks exactly as Layer 1 stores them.

## Rationale

Local disk then sits at the same trust level as Google Drive: a stolen laptop,
a mis-scoped backup or a shared host leaks nothing. The system exists to make
"the provider is exposed" a non-event; caching plaintext would reintroduce
exactly the exposure it was built to remove.

The cost is one AES-NI decrypt per cache hit, which is far cheaper than the
disk read it follows. There is no measurable benefit to caching plaintext.

Content addressing pays off again here: blocks are immutable, so the cache has
no invalidation logic, no coherence protocol and no staleness. Verifying the
block hash on read gives free detection of local bit rot.

## Consequences

- Write-through by default. Write-back is permitted but must never acknowledge
  before the local write is fsync'd and journalled, so the exposure is
  ordinary write-back risk rather than an invented one.
- Only clean blocks may be evicted; unflushed blocks are pinned. The dirty set
  therefore needs a cap and backpressure, or a fast writer behind a slow uplink
  fills the disk and wedges.
- A large sequential read would flush the working set through an LRU. Either
  do not cache blocks fetched during a detected sequential scan, or use a
  scan-resistant policy.
