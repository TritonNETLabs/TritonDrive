# ADR-0066: Changes reach the accounts as they are made

**Status:** Accepted — 2026-12-14. Amends ADR-0008 (a new kind of object,
`j/`, and a snapshot part named `journal`), ADR-0012 (the control plane's
records reach the accounts between snapshots too), ADR-0022 (a pack waiting
for more pieces goes up when a batch of changes needs it), ADR-0035 (a
block a sync leaves waiting is uploaded within seconds) and ADR-0065 (a
write also needs as many accounts taking uploads as the pool's records go
to). Amended by ADR-0067: a save waits for the batch after it, cut at once
but no sooner than a second after the last.

## Context

A pool's records are three SQLite databases on the node:

- the **namespace**: volumes, folders, files and the blocks that hold them;
- the **system records**: users, groups, shares, volume keys, disks and
  settings;
- the **placements**: where each block's pieces are.

The accounts got a copy of all three every 15 minutes, and at shutdown: the
metadata snapshot. A machine lost between two snapshots lost up to 15
minutes of changes. Files saved since were gone, though their blocks were
in the accounts: nothing named them, so an import deleted them. Deletes,
renames, new users and new shares were gone too.

The node's disk is not a safe place. Deployments put the cache on a disk
that can go at any time, and a protection profile that survives losing an
account means little if losing the machine loses the last minutes of work.

Snapshots every minute would not do: each copies whole databases to every
account, and spends daily upload limits on rows that did not change.

## Decision

**Every change to the records goes to the accounts within seconds, as a
small batch of the rows changed.** The snapshot stays, every 15 minutes and
at shutdown, as the starting point the batches follow.

### What a batch holds

- **Rows, not statements.** SQLite's pre-update hook, on the node's own
  connection to each database, says which rows a write touches: their keys
  only. Cutting a batch reads those rows as they are then, in one read
  transaction: a row there is written whole, a row gone is deleted.
  Replaying a batch twice, or one cut after a write rolled back, gives the
  same result. Foreign-key cascades, `REPLACE` and triggers all report
  through the hook. A table's key is its primary key, else a unique index on
  columns that cannot be null, else the whole row, counted.
- **Counters too.** `AUTOINCREMENT` counters can move with no row changed
  (`INSERT OR IGNORE`), so every batch carries them.
- **Only what an import uses.** All of the namespace and the placements;
  of the system records, the tables an import merges (users, groups,
  shares, volume keys, disks, settings). The node's own tables -- sign-ins,
  the audit log -- stay with the node, as they always did.
- **Sealed** by Layer 2 with the pool's keys, as snapshot parts are.
  Batches are deflated, at most 1 GiB, and named
  `td/<pool>/j/<epoch>/<number>`.

### When it goes up

Every 5 seconds, if something changed and no batch is waiting to go up:

1. cut the namespace and system changes;
2. upload every block still on the node, packs included -- the rows just
   cut may name any of them -- waiting up to a minute;
3. cut the placements, which now place those blocks;
4. seal and number the batch, and upload it.

**Records follow data**: a batch goes up only after every block it names.
One that fails is tried again, from 1 second up to a minute apart, before
the next is cut. A step that fails leaves its changes for the next batch.

Why 5 seconds: it is the pack timer (ADR-0022). Every second would make
many tiny packs, and spend daily upload limits five times as fast, for
little: a machine lost loses at most the last few seconds either way.

### How many copies

Each batch goes, whole, to **one more account than the strongest
protection in use can lose**: 1 for Single, 2 for Mirror and Parity, 3 for
Mirror ×3 and Parity ×2 -- the profiles the pool's volumes use, not every
profile it could. Each copy goes to its own failure domain; an account that
fails is replaced by another. A batch is up only once every copy is.

While the journal runs, **a write needs as many accounts taking uploads as
a batch goes to**, even under a profile that needs fewer: with Parity on
one volume, a Single volume's write needs two. Otherwise it fails, saying
why -- the records could not follow it -- and the ADR-0065 banner and
alert say so, with that number.

### Epochs

Each time the journal starts -- the node starts, the pool opens, or the
journal finds a change its hook could not see -- it begins a new **epoch**
with a random name, and asks for a snapshot at once. An epoch's batches go
up only once a snapshot of it is in the pool. Until then, changes are as
safe as they were before this decision: in the next snapshot.

A snapshot records, as a part of its own named `journal`, its epoch and the
number of the first batch after it. The changes cut while it copies go in
that batch, or, before the epoch's first snapshot, are dropped: the copies
have them. Once the snapshot is in, the batches it covers are deleted from
the accounts, and so are other epochs'.

Why a part and not a field of the superblock: builds before this one check
the superblock's checksum over the fields they know, and would refuse one
with a new field. They skip parts they don't know.

A change the hook cannot see -- another process writing a database, such
as `tritond login-link`, or a schema change -- breaks the journal's view:
it starts a new epoch and a snapshot.

### Import

An import restores the snapshot, then reads its epoch's batches in order,
from the first after it, up to the first missing or unreadable one. It
applies them, in one transaction a database, to the placements before
installing them, and to the namespace and system records before they are
installed and merged. A batch is applied with triggers and foreign keys
off: the rows are already as the triggers left them.

The import report says how many batches it applied, up to when, and why it
stopped if later ones were found. A database whose changes fail to apply is
left as the snapshot had it, and named. Nothing in the journal fails an
import: at worst, it is the snapshot alone, as before.

### Said where people look

- The pool status has `changes`: whether they go up yet (`saving`), to how
  many accounts (`copies`), since when some are only on the node
  (`since`), when they last went up, and the last error.
- The pool page says it in a line under the figures: "Recent changes: each
  goes to 2 accounts within seconds · last sent just now", or "some from
  15 min ago are only on this node".
- An urgent alert, `changes`, once changes have waited 10 minutes: "Recent
  changes are only on this machine". Fixed when they are in.
- The import result: "Changes made after the last snapshot came back too,
  up to …".

The journal runs only when the records are SQLite files in the data
directory, the default and today the only driver.

## Consequences

- Losing the machine loses the last few seconds of changes, not up to 15
  minutes. While the accounts can't take uploads, longer -- and the pool
  page and an alert say so.
- With write-back caching (ADR-0035) and packing (ADR-0022), blocks reach
  the accounts within seconds of being written, whatever the pack timer:
  a batch needs them.
- A volume under Single on a pool whose other volumes use Parity needs
  two accounts taking uploads to save files: the records must survive
  what the strongest profile survives.
- After a restart, changes are covered only once the new epoch's first
  snapshot is in, which is asked for at once.
- Snapshots pause the cutting of batches while they copy: seconds, up to
  the two minutes a snapshot waits for blocks.
- A sync still returns once the block is on the node's disk (ADR-0035),
  and the small-write log (ADR-0054) still stays on the node until merged.
  Waiting for the accounts before a sync returns is the next decision.
- Uploads per day grow by one small object per 5 seconds of changes, times
  its copies: about 35,000 a day for a pool changing all day with two
  copies.

## Tests

`sqlitedb`: `TestWatchReplaysEveryKindOfChange` (cascades, `REPLACE`,
triggers, tables without row ids, counters), `TestWatchReplaysRandomWork`
(random work, replayed at random cut points, row for row),
`TestWatchBreaksOnAnotherWriter`, `TestWatchBreaksOnSchemaChange`,
`TestWatchRetouch`, `TestChangesEncoding`. Every conformance suite of the
three databases runs again with the journal's capture on, cutting every 2
ms, and replaying the cuts must give the live database row for row:
`sqlitesystem.TestConformanceWatched`, `sqlitemeta.TestConformanceWatched`,
`redundancy.TestSQLitePlacementsWatched`.

`redundancy`: `TestRecordCopies`, `TestRecordsUseSpares`,
`TestRecordsNeedEnoughAccounts`.

`stack`: `TestJournalKeepsChangesPastTheSnapshot` (packed and unpacked
blocks, an overwrite and a delete come back on a new node, with no
scan), `TestJournalLosesTheNodeAtEachStep` (the node lost after each step
of a batch, and with a batch on one account of two: the new node gets
exactly the batches that reached the accounts, and every file it gets
reads), `TestJournalAcrossSnapshots`, `TestJournalWaitsForItsSnapshot`,
`TestJournalStartsAgainAfterAnotherWriter`, `TestImportWithoutTheJournal`.

`server`: `TestImportBringsBackRecentChanges` (files, a delete, a user and
a share made after the last snapshot, with packs lingering an hour, come
back from a copy of the accounts taken while the node ran),
`TestAlertChanges`. The web app's `ChangesLine` and `importedChanges`
tests.
