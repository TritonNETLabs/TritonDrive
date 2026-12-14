# ADR-0018: Range reads from the cache, and read-ahead

**Status:** Accepted — 2026-11-27. Amends ADR-0004 (verifying every cache
hit) and ADR-0007 (what it says about the cache). Amended by ADR-0023: a
file read in order has its next blocks fetched in the background. With
ADR-0071's 16 MiB blocks, a streaming handle holds up to 32 MiB.

## Context

The speed figures of ADR-0017 showed a WebDAV download of a 48 MB file
reading 431 MB of blocks from the pool, and taking 2.8 seconds when the
upload had taken 0.5. A benchmark through the whole stack (a parity pool of
three local folders, the cache on) reproduced it, and a CPU profile found two
causes, one on top of the other:

- **Small reads, big frames.** HTTP servers, `io.Copy` and SFTP clients read
  32 KiB at a time. Layer 2 authenticates whole frames of 256 KiB, so each
  32 KiB read fetched and decrypted a whole frame: nine times the bytes,
  and one request to the pool per read -- 1,476 for 48 MB.
- **Every cache hit verified the whole block.** Each of those requests made
  the cache read the whole 4 MiB block file and hash it with SHA-256, to
  return 256 KiB: 6.2 GB read and hashed for a 48 MB download, 87% of the
  time. Reading from the cache was eleven times slower than reading from
  the folders without it.

Without a cache, every 32 KiB read was a request to a storage account; at a
cloud provider's 50 ms per request that is over a minute for 48 MB.

## Decision

**A cache hit for part of a block reads only that part, unverified.** Only a
whole-block read is checked against the block id. This is the rule ADR-0007
already set for range reads below the cache, and the same safety net
applies: Layer 2 authenticates every frame it decrypts, and when one fails
it reads the whole block, which the cache verifies, dropping a damaged copy
and fetching a good one. The read that meets the damage still returns the
right bytes. A damaged unflushed write-back block is still reported, as
before.

**Each open file reads ahead** (`crypto.ReadAhead`, one per `vfs.File`
handle). It keeps the plaintext of the frames it last fetched. While reads
stay sequential each fetch takes twice the frames of the one before -- one
frame, two, four, up to the rest of the block -- so a file read from start
to end costs about one request per block, whatever size its reads are. A
read more than a block away from where the reader was expected is random
access: it fetches only its own frames, as before, without waiting on the
handle's lock, and the window starts again at one frame. The latest two
fetches are kept, so reads arriving out of order -- an SFTP client keeps
many outstanding -- do not evict each other at a block boundary. Writes the
handle has not committed are read from its buffers as before, and a commit
starts a new reader, so nothing fetched ahead is ever stale.

`cache_read_bytes_total` counts what the cache reads from disk, so its cost
per byte served is visible next to the pool's read bytes.

## Consequences

Measured with `server.BenchmarkDownload` (48 MB, parity over three local
folders, Docker on 16 CPUs), before and after:

| Reads of | 32 KiB | 256 KiB | 1 MiB | 4 MiB |
| --- | --- | --- | --- | --- |
| Cache on | 20 → 1,424 MB/s | 145 → 1,407 MB/s | 429 → 1,405 MB/s | 917 → 1,339 MB/s |
| Cache off | 227 → 1,044 MB/s | 991 → 1,015 MB/s | 1,413 → 987 MB/s | 992 → 1,039 MB/s |
| Account requests, cache off | 1,496 → 28 | 208 → 26 | 69 → 27 | 35 → 25 |

The pool and the cache now read one byte per byte downloaded, against nine
and about 130 before.

- Downloads are fast whatever the client's read size; the cache is faster
  than the disks behind it again.
- Without a cache, large reads from fast local disks are up to a third
  slower than before: read-ahead fetches whole blocks, and a whole-block
  read is verified across its shards where a 1 MiB range was not. Requests
  per file fall by more than half even for 1 MiB reads, which is what
  matters for cloud accounts, and corruption is found sooner.
- Bit rot in the cache is no longer found by a range read that misses it;
  it is found when Layer 2 reads the damaged frame, or by any whole-block
  read. Nothing unverified reaches a reader.
- A streaming handle holds up to two blocks (8 MiB) of plaintext, freed
  when it closes. Many handles streaming at once use that much each.
- Fetches are still synchronous: a reader waits for each block in turn.
  Fetching the next block while the current one is read would hide a cloud
  provider's latency too; that is the next step for cloud read speed.
