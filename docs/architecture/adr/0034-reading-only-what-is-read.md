# ADR-0034: Reading only what is read

**Status:** Accepted — 2026-11-29. Amends ADR-0018 (a cache miss fetched
the whole block) and ADR-0023 (a pack's second miss read it whole, every
time). Amended by ADR-0063: the miss whose whole read fails reads its piece
alone too.

## Context

The speed bench's cold reads (phase 3 of `test/e2e/PLAN.md`) fetched far
more than they read.

- **Parallel misses read one pack many times.** The AWS CLI fetches ten
  objects at once. Reading 10,000 small files cold it downloaded 1.2 GiB
  for 196 MiB. ADR-0023 reads a pack whole on its second miss and then
  forgets it, so with ten misses on one pack every other miss started
  another whole read, and none shared one already running.
- **A cache miss fetched the whole block.** A thumbnail view reads the
  first 64 KiB of each photo. The cache answered each miss by fetching the
  whole 4 MiB block and keeping it, sixteen times what a frame -- the
  256 KiB unit Layer 2 authenticates (ADR-0003) -- needs. The bench's own
  thumbnails were 256 KiB files, a frame each, so it showed whole files
  fetched; its photos are now 3 MiB.

## Decision

- **Parallel misses on one pack share one whole read of it.** A miss while
  the pack is being read whole waits for that read and takes its piece
  from it (`pool_events_total{event="pack_read_shared"}`). After a whole
  read the pack is remembered for the window, so a later miss -- a piece
  the cache let go -- reads that piece alone, not the pack again. A shared
  read that fails sends its waiters to read their pieces alone.
- **A reader's first fetch may fetch only its frames.** Layer 2 marks the
  first fetch of each run of sequential reads (`blockstore.WithFirstRead`):
  a handle's first read, and its first after a seek. A cache that misses
  it fetches just the range, unverified like any range read (ADR-0007;
  Layer 2 authenticates every frame), and keeps nothing
  (`cache_events_total{event="range_fetched"}`). If the reader goes on,
  its next fetch is unmarked and takes the rest of the block whole, as
  before. A small block of a pack (ADR-0022) is fetched whole all the
  same, through the pack path: it costs about what its range would, and a
  pack read whole for its second piece serves the rest of its pieces --
  many small files read cold cost a request per pack, not per file.
- **A block read from the start twice is kept.** A second marked miss on
  the same block within `FirstReadWindow` (10 minutes) fetches it whole
  and keeps it, so a folder viewed again is soon local.
- Random reads, which Layer 2 makes without read-ahead, still fetch and
  keep whole blocks: a block read at random is often read at random again.

## Consequences

- A file read through costs one more request for its first block: a 3 MB
  photo opened whole takes two requests instead of one, a 1 GiB file 257
  instead of 256.
- A head read twice costs the frame, then the block; the third read is
  local.
- **Measured** in the speed run `20261129-093537-speed`: the first 64 KiB of 1,000 files of
  3 MB downloaded 75 MiB cold over NFS, S3, WebDAV and the web app, 900
  MiB the second time (the whole blocks, by design), nothing the third.
  The Linux SMB client reads ahead and fetched 973 MiB cold. Readers of
  10,000 small files at once downloaded 197 to 206 MiB for their 196 MiB,
  where the AWS CLI had downloaded 1.2 GiB and rclone 442 to 582 MiB.
- **Tests.** `redundancy.TestParallelMissesShareOneWholeRead` and
  `TestWaitingOnASharedReadHonoursItsContext`;
  `cache.TestFirstReadFetchesItsRangeOnly`,
  `TestReadsThatGoOnFetchWholeBlocks`, `TestFirstReadWindowOff`,
  `TestFirstReadsAreBounded`, `TestFirstReadOfAPackedBlockFetchesItWhole`;
  `crypto.TestReadAheadMarksTheFirstFetch`.
