# 2026-12-13 — The weekly tests' first failure: small files in a lost pack

The weekly workflow's first run (2026-12-12) failed in the losses suite.
It had a real bug behind it, not a broken test.

## What happened

`TestLossBeyondTolerance` deletes two accounts' shards of 90 files, then
checks that the files that fail are the same over every protocol and are
the ones the pool page lists. The 30 small files were in one pack, and the
pack lost its second data shard and its parity. The 15 files in its first
data shard could still be read, but:

- the first read failed 18 small files, later reads 15: the miss that
  started a whole read of the pack returned the read's error instead of
  reading its own piece, as the misses waiting on it did;
- the pool page listed all 30: `LostBlocks` listed every piece of a lost
  pack.

Other runs passed because the pack's shards fell on other accounts.

## What was built

- **The miss that starts a whole read falls back too**
  (`redundancy/neighbours.go`). A failed whole read of a pack now sends
  every miss on it to read its piece alone.
- **A repair rescues a lost pack's pieces that still read**
  (`redundancy/rescue.go`, called from `rebuild`). Pieces wholly in intact
  data shards are checked against their ids and moved to a new pack with
  all its shards, as compaction does. Only the pieces really lost stay in
  the lost pack, so the pool page lists only those files.
  `RepairResult.Rescued`, `Stats.PiecesRescued` and
  `pool_events_total{event="piece_rescued"}` count them.
- **The workflow is now called *Weekly long tests*** (`bench.yml`, which
  keeps its file name): "bench" is the repo's name for the end-to-end
  setup, which the old name assumed you knew.

## Decisions

- **Rescue rather than only list right.** Listing only the lost pieces was
  the smaller change, but it would have left the readable files in a pack
  with no protection left. ADR-0063 records it; it amends ADR-0040 and
  ADR-0034.
- **Only the repair rescues, not a read.** A read that fails queues the
  repair, which holds the pack's lock and has its intact shards in hand.

## Tests

`TestLostPackPiecesReadAfterAFailedWholeRead` (fails on the old code with
the run's own error), `TestRepairRescuesTheIntactPiecesOfALostPack`,
`TestLostReplicaPacksAndPlainBlocksRescueNothing` and `TestIntactPiece`.
The bench's test is unchanged: the next weekly run, or a run of the
`losses` suite by hand, checks it. Coverage: POOL-129, Partial, with
`TestLossPackHalfLost` proposed to force the layout.
