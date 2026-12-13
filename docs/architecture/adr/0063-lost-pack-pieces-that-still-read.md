# ADR-0063: The pieces of a lost pack that still read

**Status:** Accepted — 2026-12-13. Amends ADR-0040 (a lost pack's pieces
were all listed lost) and ADR-0034 (the miss whose whole read of a pack
failed failed with it).

## Context

The first run of the weekly long tests (`bench.yml`, 2026-12-12) failed in
the losses suite. `TestLossBeyondTolerance` writes 90 files, deletes their
shards from two accounts of seven, and checks that the files that fail to
read are the same over every protocol and are the ones the pool page lists.
The 30 small files (20 KiB each) were in one pack -- two data shards and a
parity shard -- and the pack lost its second data shard and its parity. A
pack is a block, so it was lost (ADR-0040). But a piece is a range of its
pack, and read alone (ADR-0034) the 15 in the first data shard still read.
Three answers came out:

- the first read of every file: 31 failed (13 large files, 18 small);
- every later read, over every protocol: 28 failed (13 large, 15 small);
- the pool page: 43 listed (13 large, all 30 small).

Two faults. A second miss on a pack within the window reads it whole
(ADR-0023). When that read failed, the misses waiting on it read their
pieces alone, but the miss that started it returned the error: whether a
piece that reads failed depended on which miss it was. And
`Store.LostBlocks` listed every piece of a lost pack, so the pool page
listed 15 files that read, for an administrator to restore or delete for
nothing. Those pieces also stayed in a pack with no protection left: one
more account lost and they would go too, with nothing new to say so.

It shows only when two of a pack's three shards are on the accounts that
lose them and the third is a data shard; other runs passed.

## Decision

- **The miss that starts a whole read falls back too.** If the whole read
  of a pack fails, and the read was not cancelled, `GetWithNeighbours`
  reads the piece alone, as the misses that waited on it do. A piece in
  intact data shards reads, whichever miss it is.
- **A repair rescues the pieces that still read.** When `rebuild` finds a
  pack lost it has the pack's intact shards in hand. Each live piece whose
  bytes lie wholly in intact data shards is copied out of them and checked
  against its id; together they are written as a new pack of the same
  profile, with all its shards, and moved there in one transaction
  (`writeMoves`, as compaction does, ADR-0022). `RepairResult.Rescued` and
  the counter `PiecesRescued` (`pool_events_total{event="piece_rescued"}`)
  count them. A read does not rescue: its failure queues the repair, which
  does.
- **What stays is what is lost.** The lost pack keeps its lost record and
  the pieces that did not read, and `LostBlocks` lists those, so the pool
  page lists the files that fail and no others. A pack all of whose live
  pieces were rescued is retired and purged like any (ADR-0022); until then
  its lost record names no piece, so it counts nowhere. Nothing is rescued
  from a lost replica pack (no copy is left), a plain block, a pack whose
  profile is no longer configured, or a piece with bytes in a lost data
  shard.

## Consequences

- After a loss beyond a profile's protection, the small files that still
  read are protected again by the next repair, and the pool page lists
  only the files to restore.
- A rescue writes a new pack about the size of the pieces it saves. If the
  write fails, the repair's error says so and the next check tries again.
  Checking a lost pack again, as every light scrub does (ADR-0040), rescues
  nothing more unless a shard came back.
- Tests: `TestLostPackPiecesReadAfterAFailedWholeRead` (a pack loses its
  second data shard and its parity: the pieces in the first read whichever
  miss they are -- alone, after a whole read that fails, in parallel --
  and the others fail lost; on the old code it fails as the weekly run
  did), `TestRepairRescuesTheIntactPiecesOfALostPack` (the repair moves
  the pieces that read, not one deleted, into one new pack with all its
  shards; `LostBlocks` lists exactly the rest; a deep scrub rescues nothing
  more; the rest deleted, nothing is listed),
  `TestLostReplicaPacksAndPlainBlocksRescueNothing` and `TestIntactPiece`
  (pieces in, across and outside the intact data shards). The bench's
  `TestLossBeyondTolerance` is unchanged; its next weekly run checks it.
