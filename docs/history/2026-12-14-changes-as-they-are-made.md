# 2026-12-14 — Changes reach the accounts as they are made

Protection first, stage 1 of 2: a lost machine must not take the last
minutes of work with it.

## What happened

The pool's records -- the namespace, the system records and the
placements -- reached the accounts only with the metadata snapshot, every
15 minutes and at shutdown. A machine lost between two snapshots lost up
to 15 minutes of changes. The files written meanwhile were in the accounts
already, but nothing named them, so an import deleted them. Deployments
are moving the cache to a disk that can go at any time.

## What changed

- `sqlitedb`: `Watched(path, tables...)` names a database before it
  opens. A pre-update hook on the node's writer records the keys each
  write touches; `Watch.Cut` reads those rows as they are, in one read
  transaction, as rows to write or delete, with the `AUTOINCREMENT`
  counters. `Apply` replays cuts onto a copy, in one transaction, with
  triggers and foreign keys off. Another writer, or a schema change,
  breaks the watch (`ErrBroken`). `Changes` has a binary encoding.
- `cache`: `Pending` and `Settle` upload the blocks waiting now, packs
  included, and wait for them.
- `redundancy`: `PutRecord` stores a batch whole on `RecordCopies`
  failure domains -- one more than the strongest profile in use survives
  losing -- with spares. While records are kept, `storeAs` refuses a
  block when fewer domains take uploads than a batch needs, and the
  profile status says so, so ADR-0065's banner and alert cover it.
- `pool`: batches are `td/<pool>/j/<epoch>/<n>`; `ListJournal`,
  `ReadJournal`, `PruneJournal`.
- `stack`: `RunJournal` cuts, settles, cuts the placements, seals and
  uploads a batch every 5 seconds. Each start is a new epoch, which asks
  for a snapshot and sends nothing until one is in. `SnapshotWith` takes
  Layer 3's copies inside the snapshot, in step with the batches, and
  writes a `journal` part. Import reads the batches up to the first gap,
  applies them to the placements, and offers `ApplyJournal` for Layer 3's
  parts; `ImportReport.Journal` says how far it got.
- `server`: watches `system.db` (the tables an import merges) and
  `metadata.db`, runs the journal once the namespace is open, snapshots
  through `SnapshotWith`, applies the batches on import before installing
  and merging, and reports `changes` in the pool status and the import
  result. An urgent `changes` alert after 10 minutes waiting, measured in
  real elapsed time.
- The web app: a line under the pool's figures ("Recent changes: each
  goes to 2 accounts within seconds · last sent just now"), and the import
  result says how far it got.
- The bench: `Settle` also waits for the changes; `TestRecoveryFromTheClouds`
  now expects the files written after the last snapshot back; a new
  scenario, `TestRecoveryLostMidCopy`, loses the machine in the middle of
  a copy.
- ADR-0066; status notes on ADR-0008, 0012, 0022, 0035 and 0065;
  `layer1.md`, `layer3.md`, `layer4.md`, AGENTS.md, the operations guide
  (import, *Changes as they're made*, the alerts and their kinds, small
  files), coverage POOL-87, POOL-111 and a new POOL-130, PLAN.md.

## Choices

- **5 seconds**, the pack timer. Every second would make many tiny packs
  and spend daily upload limits five times as fast.
- **Rows, not statements**: a batch holds rows as they are when cut, so
  replays are idempotent and rolled-back writes harmless.
- **A snapshot part, not a superblock field**, for the journal's start:
  older builds check the superblock's checksum over the fields they know.

## Tests

- New: the watch tests in `sqlitedb` (every kind of change, random work
  replayed at random points, other writers, schema changes); every
  conformance suite of the three databases again with the capture on,
  cutting every 2 ms and replaying row for row; `redundancy`'s record
  copies, spares and the write gate; `stack`'s journal tests, the node
  lost after each step of a batch and with a batch on one of its two
  accounts; `server.TestImportBringsBackRecentChanges` and
  `TestAlertChanges`; web tests for the line and the import text.
- gofmt and vet are clean, for the bench too. Every Go package passes with
  the race detector; the FUSE, SMB and NFS adapters skip themselves
  without `/dev/fuse` (CI's `shares` job runs them). The web type check and
  its 249 tests pass.
- A write of 500 KB in the server tests took 30 to 45 s with or without
  the journal: their 256-byte blocks make 2,000 of them. The new server
  test writes 20 KB.

## Left for the bench

`TestRecoveryFromTheClouds` and `TestRecoveryLostMidCopy` run in the
weekly recovery suite. `Settle` waiting for the changes makes every
scenario wait a few seconds more after writes, and after a restart until
the first snapshot is in; `TestLossThrottlingStorm` is the one to watch.

## Next

Stage 2: a sync returns only once its data and the changes naming it are
in the accounts.
