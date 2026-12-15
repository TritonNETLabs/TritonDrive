# ADR-0071: Bigger blocks

**Status:** Accepted — 2026-12-15. Amends ADR-0003: new files' blocks are
16 MiB; 4 MiB blocks stay for files made before it, disks and S3 uploads'
staging files.

## Context

ADR-0003 chose blocks of 4 to 8 MiB, and the default was 4 MiB. Each of a
block's pieces is a request and a stored object; on Google Drive, a file.
Drive takes about two new files a second per account, rclone says, and
with Parity a 4 MiB block is three pieces of 2 MiB.

Measured with in-memory accounts: 128 MiB, Parity, three accounts that
take 200 ms a request.

| | 4 MiB blocks | 16 MiB blocks |
| --- | --- | --- |
| Any number of requests | 1.6 s, 103 requests | 1.0 s, 31 requests (the whole file buffered) |
| 3 requests a second, paced (ADR-0070) | 18.5–19.4 s | 6.4 s |

With the 32 MiB buffer of the decision below, 64 MiB to accounts 500 ms
away took 2.4 s in 19 requests, against 3.1 s in 55 with 4 MiB blocks.

## Decision

1. **A new file's blocks are 16 MiB** (`crypto.DefaultBlockFrames` 64
   frames). Each file records its own block size, so files of 4 MiB
   blocks, all made before this, are read and changed as before, and keep
   their blocks. The stored format is unchanged.
2. **Small blocks, 4 MiB** (`crypto.Options.SmallBlockFrames`), for files
   written in small scattered pieces or by several writers at once, where
   a 16 MiB block would be stored again for each piece: a disk's pieces
   and an S3 upload's staging file. Layer 3 makes those with small blocks
   when the context asks (`vfs.WithSmallBlocks`); `crypto.Engine.NewFile`
   makes an empty file of either.
3. **A handle buffers as many bytes as before**, 32 MiB:
   `vfs.Options.MaxDirtyBlocks` counts small blocks, so 2 blocks of
   16 MiB. **Fetching ahead too**: `PrefetchBlocks` counts small blocks,
   16 MiB ahead, one block of 16 MiB.
4. **The web app's upload pieces are 16 MiB**, one block each. Pieces of
   8 MiB would leave each block half stored by one piece, and stored again
   whole by the next.

## Consequences

- A quarter of the requests for a file written or read in order. On
  Drive with Parity, 16 MiB of a file is 3 Drive files, not 12. Pieces
  over 5 MiB go to Drive in two requests (a session, then the data), so
  it is 6 requests, not 12.
- A small change in the middle of a big file stores up to 16 MiB again,
  not 4. Files changed in place a little at a time -- databases, virtual
  machine images kept as files -- pay it. Disks don't.
- A file made before keeps its 4 MiB blocks, also when written again in
  place. A file made anew -- a copy, an upload, a program that saves to a
  new file and renames it -- has 16 MiB ones.
- A read of part of a file still fetches only the frames it needs. A
  streaming reader holds up to two blocks: 32 MiB, not 8 (ADR-0018).
- Memory while writing is unchanged: 32 MiB buffered a file, 2 blocks
  going up at once per commit instead of 8.
- The protection is unchanged: the same pieces a block, the same rules
  (ADR-0065).
- Speed tests still move 4 MiB objects.

## Alternatives

- **Choosing the size per file from how it is written:** the size is
  fixed when the first block is stored, before the file's shape is known.
  Disks and staging files are the cases known up front.
- **Rewriting old files in 16 MiB blocks:** a full upload of everything
  stored. A file gets 16 MiB blocks when it is written anew.
- **Bigger still, 32 or 64 MiB:** fewer requests again, but a change
  stores more, a reader holds more, and a failed upload sends more again.

## Tests

`crypto`: `TestBlockSizesByDefault`, `TestNewFileBlockSizes` (a new file
of either size written, changed -- one block of its size stored again --
and read; sizes that are not whole frames, or too big, refused),
`TestFetchAheadInBytes`, `TestGeometry`, `TestProductionGeometry` (16 MiB
on the wire). `vfs`: `TestNewFilesBlockSizes` (the engine's blocks, small
ones when asked, a file keeping its blocks whoever writes it next, a
disk's pieces small), `TestBufferInBytes`, `TestDiskPieceSize`.
`adapter/s3`: `TestMultipartInPlace` (in place stores fewer bytes than a
copy), `TestMultipartPartsAtOnce` (the staging file's small blocks).
`server`: `TestBigFileGoesUpAtOnce` (16 MiB blocks),
`TestBigFileToBusyAccounts` (both sizes: 4 MiB refused and paced, 16 MiB
saved without a rest). `e2e`: `TestProductionGeometryOverStack` (16 MiB
blocks in 8 MiB pieces).
