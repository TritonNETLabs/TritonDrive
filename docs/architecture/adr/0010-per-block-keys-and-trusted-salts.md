# ADR-0010: Per-block keys from salts kept in trusted metadata

**Status:** Accepted — 2026-11-26. Refines ADR-0003's framing: frames no
longer bind the total frame count.

## Context

The first sketch of Layer 2 (in `crypto.go` and ADR-0003) had one AES-GCM key
per file, a nonce derived from the frame index ("derived, not stored"), and
additional data binding the file identity, frame index and total frame count.

Two later requirements break that design:

1. **Copy-on-write.** Overwriting part of a file re-encrypts the affected
   block. With one key per file and nonce = frame index, the new frame is
   sealed under the same key and nonce as the old one. AES-GCM nonce reuse
   reveals the XOR of the two plaintexts and lets an attacker forge tags. This
   is not a weakness to manage; it is a total break.
2. **Appending.** Binding the total frame count into every frame means any
   change of size re-encrypts every frame of the file.

A third threat comes from ADR-0007: Layer 1 does not verify range reads, so
whatever authenticates a range must not be under a provider's control.

## Decision

- Every block **write** draws a random 256-bit salt. The block's key is
  `HKDF-SHA256(DEK, salt, "TritonDrive L2 v1 block key" ‖ keyID)`. Frame
  nonces are still derived from the frame index and never stored; they cannot
  repeat because no key is ever used for two block writes.
- The salt is stored in **Layer 3's metadata**, beside the block id, not in
  the block. A provider replaying an old block version therefore fails
  authentication: its frames were sealed under a different salt.
- Additional data binds the format, the file key id and the frame index.
  Lengths are protected by the trusted metadata (file size, and therefore
  every block's and frame's length), not by the frames.
- All-zero blocks are holes: recorded with a zero id, never stored.
- Sealed blobs, which have no external metadata, carry their own header and
  bind a hash of it — including the total size — into every frame.

## Consequences

- No nonce reuse under any update pattern; appends rewrite only the last
  block.
- 64 bytes of metadata per block (id + salt): 16 KB per GB of file.
- Rewriting identical content produces a new block id (new salt), so
  copy-on-write never deduplicates against the old version. Deduplication was
  already limited to versions of the same file by per-file keys.
- A known-answer test freezes the construction; changing it requires a new
  format version.
