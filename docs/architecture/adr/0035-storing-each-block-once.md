# ADR-0035: Storing each block once

**Status:** Accepted — 2026-11-29. Amends ADR-0013 (released blocks) and
the cache's write-through policy: a block a writer's sync stores may wait
on local disk for a few seconds before it goes up. Amended by ADR-0066: a
block a sync leaves waiting goes up within seconds, before the batch of
changes naming it. Amended by ADR-0067: a sync's blocks go up before it
returns, unless its volume has faster saves.

## Context

Blocks are immutable and content-addressed: a block changed is a new
block, stored whole. The speed bench (phase 3 of `test/e2e/PLAN.md`)
showed writers storing the same block many times over.

| Writing 1 GiB | Uploaded, with the pool's redundancy |
| --- | --- |
| Sequential clients: WebDAV, SFTP, smbclient, the web app | 1.5 to 1.7 GiB |
| NFS 4.1 and 4.2 | 3.2 to 3.3 GiB |
| The Linux SMB client | 2.3 GiB, and 252 MiB downloaded |
| The AWS CLI and rclone over S3 (multipart) | 3.0 GiB, and 1 GiB downloaded |
| fio, random 4 KiB writes, 30 s | 6 to 8.5 GiB, at 15 to 27 IOPS |

Four causes, in `vfs.File` and the S3 adapter.

- **A full buffer committed the block being written.** A handle commits
  once it buffers more than `MaxDirtyBlocks` (8); that commit took the
  block still being written too, which went up again once filled.
- **Every sync stores partial blocks.** An NFS COMMIT, an fsync, an SMB
  flush and the mount's commit after a pause all commit what the handle
  holds, as they must: the writes are durable when they return. A block
  still being filled, or one a random write just changed, goes up at each
  sync. fio's 1 MiB direct writes sync after each one: a 4 MiB block went
  up four times. A random 4 KiB write stored a whole 4 MiB block.
- **Setting a file's time committed it.** The mount committed an open
  handle before setting its modification time.
- **Multipart uploads copied every part.** Each part was a file of its
  own; completing the upload copied them into the object, because Layer 2
  binds every frame to its file and place. Every byte went up twice; the
  parts, evicted from the cache before the copy, came back down.

## Decision

- **A commit for a full buffer takes only complete blocks.** `vfs.File`
  tracks which bytes of each buffered block it knows -- read from the
  committed version, or written -- and commits for a full buffer only the
  blocks it knows whole, unless too many partial ones are buffered.
  Others see the file grow block by block, as before. Of a block the
  handle committed half written, it knows on reading it back only the
  bytes it knew then, and of a hole -- a gap a writer out of order left --
  none: neither counts as complete until written. A handle that several
  writers share at once (`File.KeepWriting`) keeps more blocks still being
  written, a few for each.
- **An open handle takes a new modification time with its writes**
  (`File.SetModTime`) and records it when it commits; a write after it
  sets its own time, as on POSIX.
- **What a sync stores may wait on local disk** (`blockstore.WithWait`,
  the cache's `WaitFor`, 10 seconds):
  - Only the blocks likely to change again wait: one not yet complete,
    and one read back to change part of it. A complete block written
    afresh goes up at once -- one the handle had committed half written
    and has since finished too -- so a fast writer that syncs is not held
    to the dirty budget.
  - A waiting block is journalled and fsync'd, like a write-back block,
    so the sync is durable on the cache's disk when it returns; it goes up
    when due.
  - When a later commit replaces it and nothing else refers to it -- no
    other file, no snapshot -- Layer 3 cancels it (`Waiter.Cancel`): it
    never goes up. It stays readable on local disk, held, until the grace
    of ADR-0013 ends and it is deleted. A block another Put stored too is
    never cancelled.
  - Held blocks are out of the dirty budget; past `MaxHeldBytes` the
    oldest go up after all. A full dirty budget sends every waiting block
    up rather than hold a writer back.
  - **Closing a handle stores what its syncs left waiting** before it
    returns (`Waiter.Upload`), and so does a mount's flush, which comes
    with every close of a descriptor -- an SMB client's close. A sync
    alone, an NFS COMMIT, a pause in writing do not.
  - A pool snapshot holds cancels (`Waiter.HoldCancels`) from copying the
    namespace until every waiting block is uploaded, so the copy never
    names a block that never went up.
- **Multipart parts of one size are written in place.** The first part of
  at least 5 MiB fixes the upload's part size; every part of that size is
  written into one staging file at its place, through a handle the
  upload's parts share. Before a part is acknowledged its own blocks are
  synced (`File.SyncRangeContext`), not those of the parts still arriving
  beside it, which the handle keeps buffered until they are complete. Completing
  parts 1 to n in order appends the last part if it is of another size and
  puts the staging file in place. Anything else is copied, as before, from
  wherever its parts are. Writes of one part number take turns; a stage is
  retired only while no part uses it, so one staging file never has two
  handles.
- **Commits are counted** (`file_commits_total{cause}`,
  `file_blocks_committed_total{cause,kind}`,
  `file_blocks_read_back_total`), so what each protocol's syncs cost shows.

## Consequences

- An acknowledged fsync, NFS COMMIT or S3 part may be on the cache's disk
  only for up to 10 seconds, as small files already are for up to 5
  (ADR-0022). A close is in the clouds when it returns, as before. Losing
  the cache's disk loses at most those seconds of synced writes.
- Random writes that sync -- databases, virtual machine images -- still
  rewrite a whole block per sync on local disk. Only the version a later
  sync leaves goes up.
- A restart uploads what was waiting or held: their journal rows are
  dirty.
- **Measured** in the speed run `20261129-093537-speed`, against the table above:

  | Writing 1 GiB | Uploaded, with the pool's redundancy |
  | --- | --- |
  | Sequential clients | 1.5 GiB |
  | NFS 4.1 and 4.2 | 1.7 and 2.3 GiB |
  | The Linux SMB client | 2.0 GiB, and 179 KiB downloaded |
  | The AWS CLI and rclone over S3 | 1.5 GiB, and 134 KiB downloaded, at 52 MiB/s instead of 31 to 36 |
  | fio, random 4 KiB writes, 30 s | 3.2 to 4.2 GiB |

  NFS 4.2 varies from run to run with when the client commits: the run
  before uploaded 2.0 GiB.
- **Tests.** `vfs`: `TestFullBufferCommitsCompleteBlocksOnly`,
  `TestOutOfOrderWritesCompleteABlock`, `TestScatteredWritesStillCommit`,
  `TestWritersSharingAHandle`, `TestSyncRangeCommitsItsBlocksOnly`,
  `TestSetModTimeWaitsForTheCommit`, `TestCommitCauses`,
  `TestSyncedBlocksReplacedNeverGoUp`, `TestSnapshotsKeepSyncedBlocks`,
  `TestReplacedSyncedBlocksStayReadable`, `TestRewrittenBlocksWait`;
  `cache`: `TestSyncedBlocksWaitThenGoUp`, `TestCancelledBlocksNeverGoUp`,
  `TestClaimedBlocksGoUpAnyway`, `TestUploadStoresWaitingBlocksNow`,
  `TestHeldCancelsWaitForTheSnapshot`, `TestHeldBlocksAreBounded`,
  `TestWaitingBlocksGiveWayToWrites`; `s3.TestMultipartInPlace`,
  `s3.TestMultipartPartsAtOnce`.
