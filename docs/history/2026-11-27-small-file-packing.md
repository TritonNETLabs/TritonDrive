# 2026-11-27 — Packing small blocks

The maintainer asked for small-file packing next. The plan, agreed before
building, turned on one decision, which the maintainer took: small files are
acknowledged once saved on the node's disk and uploaded in packs seconds
later, on by default. ADR-0022 records the result.

## What was decided

- **Packing is in Layer 1**, not Layer 3 as ADR-0009 had it. A pack is an
  ordinary block to the redundancy layer; a small block becomes a piece,
  (pack, offset, size) in the placement database, addressed by its own id.
  Files, reference counts, volume snapshots and restores did not change,
  and the tail blocks of large files pack too.
- **The cache's write-back journal** holds small blocks until their pack
  goes up: 4 MiB gathered, 5 s waited, or a flush. Large blocks are written
  through as before. Metadata snapshots flush first.
- **Deletes retire, compaction rewrites**, and retired packs are purged
  after the grace released blocks get, so readers and the newest snapshot
  never meet a deleted pack.
- **Packs carry no header**: it would show providers the sizes packing
  hides. Packs are described in the placement database only, which every
  snapshot carries.

## What went wrong, and what it taught

- **A test that could not fail.** The first server test waited for every
  pack to upload before shutting down, so it passed whether or not
  snapshots waited for packs. Writing the mutation list made the gap
  obvious before running it; `stack.TestSnapshotWaitsForPacks` (one-hour
  linger, snapshot, lose the machine, import) now catches it.
- **Two mutations "caught" by compile errors.** Removing a condition left a
  variable unused, so the copy did not build and the script counted a
  failure. Checking that a mutant fails a *test*, not the build, matters;
  rewritten to keep the variables used, both were caught by tests.
- **One equivalent mutant.** The per-block uploader skips small blocks, but
  no path ever queues one there; the check is kept as a guard.

## Checked

- `placementtest` pack cases for both drivers; redundancy, cache, stack and
  server tests; twelve mutations of the packing code, all caught (one
  equivalent, explained above).
- `server.TestSmallFilesOverASlowProvider`: 40 files of 20 KiB over three
  accounts at 50 ms a request, written in 2.40 s without packing and 0.43 s
  with it; 117 provider objects against 3.

## Not done

- Repacking small blocks stored before packing was turned on.
- Reading a whole pack into the cache when one piece is read.
