# ADR-0013: Released blocks are deleted after a grace period; releases are computed inside the transaction

**Status:** Accepted — 2026-11-26. Refines ADR-0009.

## Context

ADR-0009 gives Layer 3 block lifetime: pin before `Put`, reference on
publish, delete when the last reference goes. Two problems appeared when
implementing it.

1. **Snapshots.** Pool import restores Layer 3's database from the newest
   metadata snapshot. If a file is deleted after that snapshot and its blocks
   are deleted at once, an import restores a file whose blocks no longer
   exist: data loss on exactly the path meant for disasters.
2. **Races.** A delete that read a file's block list outside its
   transaction could race a concurrent commit to that file: the commit
   publishes new blocks, the delete releases the old list, and the new
   blocks keep a reference forever.

## Decision

- A block whose reference count reaches zero moves to a **released** list
  with a timestamp. `vfs.FS.Purge` deletes released blocks only after
  `DeleteGrace`, which the server sets to at least three snapshot intervals
  (minimum one hour). The newest snapshot therefore never refers to a block
  that has been deleted.
- Stored-but-unpublished blocks (a failed commit, or a block superseded
  within one commit) are **discarded** into the same list rather than
  deleted immediately.
- **Everything that decides which blocks lose a reference is read inside the
  metadata transaction**: deleting a subtree, replacing a rename target or
  dropping a volume decodes the affected files' content in the transaction
  that removes them. A content commit names the exact version it replaces
  and fails with a conflict otherwise.
- Reconciliation deletes pool blocks that are neither referenced, pinned nor
  released.

## Consequences

- Space is reclaimed with a delay of the grace period.
- An open handle on a deleted file keeps reading until the grace ends, like
  an unlinked POSIX file.
- A commit must finish within the pin lifetime (one hour by default) or
  reconciliation may collect its blocks; commits are bounded by
  `MaxDirtyBlocks` (32 MiB) so this holds on any usable link.
