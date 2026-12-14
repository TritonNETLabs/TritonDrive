# ADR-0022: Packing small blocks

**Status:** Accepted — 2026-11-27. Amends ADR-0009 point 3: small files
are packed by Layer 1, not Layer 3. Amended by ADR-0023: a second piece of
a pack missed within 30 s reads the whole pack into the cache. Amended by
ADR-0066: a pack waiting for more pieces goes up when a batch of changes
names one of them. Amended by ADR-0067: a pack waiting for more pieces
goes up at once when a save needs one of them.

## Context

Every block costs k+m provider objects (three for parity 2+1), and its
upload must finish before the write that made it is acknowledged. A small
file is one block, so a folder of 10,000 small files is 30,000 uploads, one
file at a time: Explorer, Finder and SFTP clients copy sequentially, waiting
for each file. That is slow over any provider, and it is what Google Drive's
request quota punishes (ADR-0003). Providers also learn how many small files
there are and how big each is, from the objects.

Packing small files into shared objects only helps if many go into one
upload. Grouping only what arrives at the same moment does nothing for
one-at-a-time copies, so a small file has to be acknowledged before its pack
is stored. The cache already has a journal for exactly that: write-back mode
fsyncs a block and records it dirty before acknowledging, uploads it later,
and survives restarts (R5).

ADR-0009 put packing in Layer 3, as (block, offset, length) per file. That
would change Layer 2's file format, every reference count, snapshots
(ADR-0021), restores, and compaction would have to rewrite file records,
history included.

## Decision

- **Packing is in Layer 1.** A pack is an ordinary block to the redundancy
  layer -- encoded, scrubbed, repaired, drained like any other -- whose
  bytes are small blocks side by side. Each small block is a piece: the
  placement database maps its id to (pack, offset, size). Layers 2 and 3
  keep addressing it by its own id; file formats, reference counts,
  snapshots and restores do not change, and the tail block of a large file
  is packed too. Layer 1 still knows nothing about files.
- **Small blocks are acknowledged once journalled.** With packing on (the
  default; `TD_PACK=off` turns it off) and a cache, a block under 1 MiB is
  fsync'd and journalled before `Put` returns, whatever the write policy,
  and uploaded with others of its profile as one pack when 4 MiB have
  gathered or the oldest has waited 5 s. Large blocks are written through as
  before. If the node's disk dies before a pack is up, the small files in it
  are lost: seconds of data, longer while providers are unreachable (the
  blocks wait and retry; the pool page and `/metrics` show how much is
  waiting).
- **Snapshots wait for packs.** `Stack.Snapshot` flushes the cache before
  copying the placement database, waiting up to two minutes; a snapshot that
  cannot is not taken and the previous one stands. An imported pool
  therefore never names a block that never reached the cloud.
- **Encryption is untouched.** A piece is its file's ciphertext under the
  file's own key and a fresh salt (ADR-0010). Packing and compaction copy
  ciphertext and never need a key.
- **Deletes and compaction.** Deleting a piece removes its record; a pack
  left with no pieces is retired, and deleted after the grace released
  blocks have (ADR-0013), so readers finish and the newest snapshot stays
  readable. Hourly, packs less than half live are rewritten: their live
  pieces move to new packs in one transaction per pack, and the old packs
  retire.
- **Reads** of a piece are range reads of its pack: one request per small
  file, as before. A whole piece is checked against its id; a bad one is
  taken from the whole pack, which is verified and repaired.

## Consequences

- Measured (`server.TestSmallFilesOverASlowProvider`: three accounts at
  50 ms a request, 40 files of 20 KiB written one after another, real block
  sizes): 2.40 s to write without packing, 0.43 s with it; 39 blocks
  stored against 1 pack -- 117 provider objects against 3. With packing the
  data reached the providers 5.8 s after the first write, waiting out the
  linger because 800 KB never fills a pack.
- Providers see packs of about 4 MiB instead of one object per small file:
  less is revealed about file counts and sizes.
- Durability changes for small blocks only, by seconds, and only against
  losing the node's disk; that is the price of the speed, and `TD_PACK=off`
  undoes it. Packing needs the cache (`TD_CACHE_SIZE` > 0).
- Packs are described only in the placement database, which every metadata
  snapshot carries; recovery by scanning alone (no snapshot) cannot find
  pieces. Packs are not self-describing on purpose: a header would show
  providers the sizes packing hides.
- Small blocks stored while packing is off (`TD_PACK=off`, or no cache)
  stay one block each when it is turned on: they are not repacked. No pool
  predates packing, and with packing on every small block is packed, so
  repacking is not planned (decided 2026-11-28). Reading a whole pack into
  the cache when one piece is read came with ADR-0023.
