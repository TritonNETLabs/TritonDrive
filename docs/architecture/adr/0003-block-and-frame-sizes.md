# ADR-0003: Two granularities — 256 KiB frames inside 4–8 MiB blocks

**Status:** Accepted — 2026-09-18. The additional-data binding below is refined by ADR-0010: frames bind the file key id and frame index; per-block keys and trusted metadata replace binding the total frame count. Amended by ADR-0071: new files' blocks are 16 MiB; 4 MiB blocks stay for files made before it, disks and S3 uploads' staging files.

## Context

Encryption wants small units so that a range read decrypts only what it needs.
Cloud storage wants large units, because per-object overhead and API request
quotas dominate at small sizes. One size cannot satisfy both.

## Decision

Two nested units.

**Frame — 256 KiB on the wire, Layer 2.** The AEAD unit. Each frame is sealed
independently with AES-256-GCM, giving seekable random access and per-frame
integrity. 256 KiB is chosen because Google's resumable upload protocol
requires chunk sizes to be multiples of 256 KiB, so frames tile upload chunks
exactly. Overhead is a 16-byte tag, 0.006%; the nonce is derived, not stored.

**Block — 4–8 MiB, Layer 1.** The storage and erasure-coding unit. A block
contains a whole number of frames, so plaintext range → frames → blocks stays
exact integer arithmetic with no partial-frame cases.

## Rationale

At 64 KiB blocks a 1 GB file becomes 16,384 objects. Google Drive enforces a
per-user *request* quota (on the order of 1,000 requests per 100 seconds), not
a bandwidth cap, so small blocks make ordinary files unusable and explode the
metadata. At 256 MiB, repair becomes expensive, memory pressure rises and
random access degrades. 4–8 MiB puts that same 1 GB file at 128–256 blocks.

`BlockStore.Get` takes an offset and length so a small read does not fetch a
whole block; both Google Drive and S3 support HTTP range requests, so this
pushes to the provider.

## Consequences

- Frame geometry is fixed at compile time; changing it is a format change and
  needs a version field in the file metadata.
- Additional data on each frame must bind file identity, frame index and total
  frame count, or frames can be reordered, swapped between files, or truncated
  undetectably.
