# ADR-0023: Fetching ahead

**Status:** Accepted — 2026-11-27. Amends ADR-0018, whose read-ahead waited
for each block in turn, and ADR-0022, whose reads took one request per small
file.

## Context

ADR-0018 made a file read from start to end cost one request per block, and
ADR-0022 packed small files into shared objects. Both left the reader
waiting: a block is fetched only when the reader reaches it, and a small file
only when it is opened. Over a cloud account every wait is a round trip.
`e2e.TestReadSpeedOverASlowProvider` measured it with the memory provider,
three accounts, real block sizes and a cold cache: a 48 MiB file read in
32 KiB pieces, then 150 small files (4 to 40 KiB) one after another, as a
folder is copied out.

| Network | 48 MiB file | 150 small files |
| --- | --- | --- |
| 50 ms a request, unlimited bandwidth | 836 ms (60 MB/s), 25 requests | 8.0 s, 151 requests |
| 150 ms a request, the accounts sharing 100 Mbit/s | 6.2 s (8.1 MB/s), 25 requests | 23.5 s, 151 requests |

The large file paid the latency once per block. Each small file paid it
once, although the 150 were in the same pack, written together.

To measure this, the memory provider got a download line shared by the
accounts it is given to (`memory.Link`, setting `download`): a test can now
model a home connection, not only latency.

## Decision

- **Small files: the second miss reads the whole pack.** The cache asks the
  layer below for the block and its neighbours
  (`blockstore.NeighbourReader`). The redundancy layer reads the first piece
  of a pack that the cache misses on its own, as before. If a second piece of
  the same pack is missed within 30 seconds (`NeighbourWindow`), it reads the
  whole pack in one verified read and hands up the pack's other live pieces.
  The cache keeps them as clean blocks. One stray read costs nothing extra.
  Reading a folder costs two requests per pack, not one per file.
- **Large files: the next blocks are fetched in the background.** Once a
  handle's read-ahead window has grown to a whole block (the reader has read
  about a block in order), Layer 2 asks the store (`blockstore.Prefetcher`)
  to fetch the next four blocks (`PrefetchBlocks`). From then on it asks for
  one more each time the reader enters a block. Holes are skipped, and
  nothing is asked past the file's end. The cache fetches each block whole,
  verified, into its cache at most 16 at once across the node
  (`PrefetchLimit`), and skips the rest. A reader that reaches a block still
  being fetched waits for that fetch, on the block's lock, instead of
  fetching it again. Random reads do not fetch ahead. Closing the handle,
  aborting it, or committing a new version cancels its fetches. The fetches
  do not end with the read that asked for them.
- **No deadlock between a read and the blocks it brings.** The cache takes
  the locks of kept neighbours with `keylock.TryLock` and skips any block
  that another operation is reading or writing. Two reads of one pack at once
  therefore never wait on each other.
- **Blocks fetched ahead are on probation.** They enter like any other block
  read from below: verified, clean, in the probation segment. Room for them
  is made from blocks read only once before any block read more often. They
  are marked as fetched ahead until first read.
  `cache_events_total` counts `prefetched`, `kept`, `ahead_used`,
  `ahead_unused` (evicted unread) and `prefetch_skipped`.
  `pool_events_total{event="pack_read_whole"}` counts whole-pack reads.
- **Nothing above Layer 1 changes in kind.** Layer 2 only names blocks it
  will read. Layer 1 still knows nothing about files, and stores without a
  cache ignore the requests.

## Consequences

Measured again, same test:

| Network | 48 MiB file | 150 small files |
| --- | --- | --- |
| 50 ms a request, unlimited | 836 ms → 264 ms (191 MB/s) | 8.0 s → 136 ms, 151 → 3 requests |
| 150 ms a request, 100 Mbit/s | 6.2 s → 4.35 s (11.6 MB/s) | 23.5 s → 0.6 s, 151 → 3 requests |

At 100 Mbit/s the file takes 4.0 s just to cross the line, so it is now
limited by the connection. Every block fetched ahead or kept (159) was read,
and none was evicted unread. The test now fails if nothing is fetched ahead,
if any of it is wasted, or if the small files take more than a few requests.
Without the race detector it also fails if the large file is no faster than
reading one block after another, or if the small files are not at least
five times faster than reading them one by one. Under the race detector,
decrypting the file takes longer than those bounds on its own.

The runtime image was measured the same way. A node used three S3 accounts
on an in-memory S3 server that answered each request after 50 ms, against an
image of the commit before. The files were read through the web API from a
cold cache:

| Image | 48 MiB file | 150 small files |
| --- | --- | --- |
| Before | 849 ms, 25 requests | 9.15 s, 151 requests |
| After | 308 ms, 25 requests | 1.10 s, 3 requests |

The small files' remaining time is the API's own work, one HTTP request per
file. One pack was read whole, 149 pieces were kept, 12 blocks were fetched
ahead, and all 160 were read.

- Fetching ahead needs the cache. Without one (`TD_CACHE_SIZE=0`) reads
  behave as in ADR-0018.
- A reader that stops early leaves up to four blocks (16 MiB) fetched for
  nothing, and a pack read whole brings pieces that may never be read. Both
  cost download bytes and cache space, and both show in `ahead_unused`.
  Blocks are fetched whole, as ADR-0018's reads already did.
- Sixteen fetches at once is a node-wide cap, so many streams share it. A
  block over the cap is not queued. It is read when the reader reaches it,
  as before.
- The neighbour window is per node and in memory. After a restart the first
  miss in a pack is read alone again.
- Small files written while packing was off (one block each) still cost one
  request each.
