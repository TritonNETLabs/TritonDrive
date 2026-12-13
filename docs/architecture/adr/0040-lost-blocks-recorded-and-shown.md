# ADR-0040: Lost blocks recorded and shown

**Status:** Accepted — 2026-12-02. Amends Layer 1's status (R11) and the
pool page (L4-R3): a block too few of whose shards are left to rebuild it is
recorded lost, the pool's health says "lost", and the pool page lists the
files it leaves unreadable. Amended by ADR-0063: a lost pack's pieces that
still read are moved to a new pack, so only the pieces really lost are
listed.

## Context

The end-to-end bench's losses suite (PLAN.md, phase 4) deletes the shards
of 90 files written in one window from two of seven accounts, more than the
parity profile -- two data shards and one parity -- can rebuild for a block
with a shard on each. Seven of the files failed to read over every protocol,
each with an error, none wrong; the pool page then said "healthy, 0 of 367
blocks degraded, 0 waiting for repair", after a light scrub and repairs.

Layer 1 knew. A read with too few shards failed and queued a repair; the
repair found too few intact shards, counted the block in an in-memory
counter (`unrecoverable`), and returned an error the scrub logged. Nothing
recorded which block: the counter reset with the process, the placement
database marked no shard missing for a shard that a repair could not
rewrite, and the server's health -- the worst of healthy, degraded (blocks
lacking a shard) and attention (an account unreachable or full) -- had no
state for data gone. An administrator learned of it from a user whose file
would not open.

## Decision

- **A lost block is recorded in the placement database.** Placement stores
  gain `MarkLost`, `MarkFound` and `ListLost` (migration 3 of the SQLite
  store: a table `lost` of block ids, each with when it was found lost,
  deleted with its placement), and `Summary.LostBlocks`. The redundancy
  store keeps the lost ids in memory too, read at opening, so checking a
  block costs no query.
- **A repair decides.** When a full check (`rebuild`) finds fewer intact
  shards than the block needs, and the shards it could not reach could not
  make up the count, the block is lost: the repair records it and fails with
  `blockstore.ErrLost`. If unreachable shards could make up the count, it is
  `ErrUnavailable`, as before, and nothing is recorded. A read that fails
  for too few shards with no transient error fails with `ErrLost` and
  queues the repair that records it; a read does not record it itself.
- **A lost block can be found again.** A light scrub gives a lost block the
  full check, as the shards being there does not mean they verify. A repair
  that finds enough intact shards, or rebuilds the block, and a read that
  returns it, record it found: an account restored from its provider's own
  backup brings its files back at the next check. Deleting the block forgets
  it, packs' purges included.
- **`ErrLost` is a kind of `ErrCorrupt`.** `errors.Is(err, ErrCorrupt)`
  holds for it, so every caller that treats a block it cannot read as
  corrupt -- Layer 3, the adapters' I/O errors -- does as before.
- **The server counts the lost blocks a file still uses.** Layer 1 lists
  lost blocks as Layer 3 knows them (`Store.LostBlocks`: a lost pack's
  pieces, each by its own id). `vfs.FS.Referenced` counts those a file or a
  snapshot's version still references; a lost file deleted stops counting
  at once, though its block waits out the grace period (ADR-0013). Any
  makes the pool's health **"lost"**, worse than attention:
  `PoolStatus.LostBlocks` (`lost_blocks`) says how many.
- **The pool page lists the files.** `GET /api/pool/lost` lists every name
  of every file that uses a lost block, by volume and path, hard links
  each (`vfs.FS.FilesUsing`, which reads every live file's record; the
  upload area left out). The web app asks only while `lost_blocks` is
  above 0, and shows the first 200, each a link to its folder; the
  dashboard and the sidebar say "Files lost".

## Consequences

- Losing data shows at once, on the pool page and the dashboard, with the
  files to restore from elsewhere or delete. Nothing was lost to show
  before (the bench's figures: `docs/history/2026-12-02-losses.md`).
- A block found lost stays so until a check finds it whole or it is
  deleted: deleting or overwriting the files clears the state, restoring
  them from a backup writes new blocks.
- Listing the files reads every file's record in every volume. It runs
  only when asked, and the web app asks only while something is lost.
- Snapshots' files are not listed: a snapshot's version that uses a lost
  block counts in `lost_blocks`, but `FilesUsing` lists live files only.
- Tests: the placement stores' contract (`placementtest`, "Lost": marked
  twice and kept once, a block with no placement not marked, kept when its
  placement is saved again, found, forgotten with the placement),
  `TestLostBlocks` (a block loses two shards of three: a read fails with
  `ErrLost`, still `ErrCorrupt`; a repair records it, and a light scrub
  keeps it lost; both shards put back, a light scrub -- every shard there
  again -- finds it, and it reads right; lost again and deleted, it is
  forgotten),
  `vfs.TestFilesUsing` (every name of a file with hard links, across
  volumes, not the upload area), and `server.TestLostFilesShown` (a file
  whose block loses two shards of three: health "lost", the file listed;
  deleted, nothing). Without the record, without the full check of a lost
  block in a light scrub, with a read's error only corrupt, counting a
  deleted file's lost block, listing only a file's first name, or listing
  the upload area, one of them fails. The bench's `TestLossBeyondTolerance` checks the pool page
  says "lost" and lists exactly the files that failed.
