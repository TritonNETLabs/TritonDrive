# ADR-0067: A save returns once it is in the accounts

**Status:** Accepted — 2026-12-15. Amends ADR-0022 (a save sends its small
blocks' pack at once), ADR-0035 (a sync's blocks no longer wait on the
node, unless its volume has faster saves), ADR-0054 (the small-write log
serves only volumes with faster saves) and ADR-0066 (a batch is cut at
once when a save waits for it, at most one a second).

Amended by ADR-0068: a batch is cut as soon as the one before it is up, at
most ten a second, and less often while accounts refuse uploads for
sending too fast -- not at most one a second.

## Context

Since ADR-0066 the pool's records reach the accounts within seconds. A
save did not wait for them. A sync, a flush, a close, an S3 part or an
upload returned once what it saved was on the node's disk:

- blocks a sync left waiting, for up to 10 seconds (ADR-0035);
- small blocks waiting for a pack, for up to 5 seconds (ADR-0022);
- small writes in the write log, until merged (ADR-0054);
- the records naming all of them, for up to 5 seconds (ADR-0066).

A program told its file was saved could lose it with the machine.
Deployments treat the cache's disk as one that can go at any time.

## Decision

**A save returns once what it saved is in the accounts: its blocks, with
its volume's protection, and every change to the pool's records made
before it.**

### What is a save

- a program's sync (fsync, `FlushFileBuffers`), and a sync of a folder;
- closing a file it wrote: over SMB, SFTP, WebDAV and the mount;
- an NFS commit, and an NFS write that asks to be stable;
- an S3 upload, and each part of a multipart one; a web app upload;
- a disk flush, or a write that asks to go straight to disk, on an
  NVMe/TCP disk (ADR-0056).

An S3 upload and a web app upload write the file aside, in the volume's
upload area, then put it in place. Writing it aside is not a save
(`File.CloseUnsaved`): the last step saves the whole file, its blocks
and its new name, at once (`Volume.SaveFile`). One wait, not two, and a
web app upload sent in pieces waits only at the end.

Not saves:

- writes no sync follows;
- the mount's commit when a writer pauses;
- changes to names alone: a rename, a delete, a new folder. They go with
  the next batch, within 5 seconds. A later save carries them too: batches
  go in order. A program that renames a file into place and syncs the
  folder, or closes the file after, knows the name holds.

### How a save waits

1. **Its blocks go up at once.** They no longer wait on the node for 10
   seconds, and small writes are not logged. A small block's pack goes up
   at once, with what else is waiting.
2. **It takes a ticket from the journal** once its records are written:
   the number of the next cut (`blockstore.Saver`, `Stack.Saving`). The
   journal cuts at once, but no sooner than a second after its last cut:
   saves made together share a batch. The save returns once that cut's
   batch, and every batch before it, is in the accounts -- or the epoch's
   first snapshot holds them.
3. **The wait holds nothing.** The file is free to other handles, and to
   the handle itself.
4. **It waits at most 30 seconds.** Then it fails with an I/O error
   (`vfs.ErrNotSaved`): the program knows it isn't safe yet. What it saved
   is on the node and keeps going up, and the handle's next save waits for
   it again. 30 seconds stays under the time SMB clients give a request.

After a restart, a save waits for the new epoch's first snapshot, which
is asked for at once. If the journal stops, a save waits for the next
one's first snapshot. If the journal should run and doesn't, saves fail
after 30 seconds, and the pool page and the `changes` alert say since when
(ADR-0066).

### Faster saves

A volume may have **faster saves**: a save returns once it is on the
node's disk, and reaches the accounts within seconds (ADR-0035, ADR-0054).
It is for databases, virtual machine disks and programs that sync after
every write, which waiting would slow to a few writes a second.

- It is off by default, for every volume, existing ones included.
- Administrators turn it on under Volumes, *How it saves*. The change is
  in the activity log (`volume.saves`).
- The volume's card and the pool page warn while it is on.
- It is kept with the volume in the namespace (`fast_saves`), so an
  imported pool has it.

Each volume's card shows how long its saves waited for the accounts, on
average and at the longest. Metrics: `save_waits_total{volume,outcome}`,
`save_wait_seconds_total{volume}`, `volume_fast_saves{volume}`.

### Without a journal

With the system records in MySQL or PostgreSQL, the journal does not run
(ADR-0066). A save then waits for its blocks alone; the records are as
safe as that database.

## Consequences

- On volumes without faster saves, nothing a save has finished is lost
  with the machine or its disk.
- A save costs upload round trips. A small file's waits for its pack, then
  for a batch naming it: two. A program saving files one at a time waits
  for each, about a second with the gap between batches; several at once
  share packs and batches. In the server's test, 40 files of 20 KiB
  written one after another to accounts answering in 50 ms took 39
  seconds, against well under a second with faster saves.
- Packing (ADR-0022) no longer spares a program that saves small files
  one at a time: each save sends its own pack. It still helps saves made
  together, and volumes with faster saves.
- Programs that sync after every write slow down a lot. They are what
  faster saves are for.
- **Upgrading makes every existing volume wait.** Turn on faster saves
  first for volumes holding databases, virtual machine disks or Kubernetes
  volumes.
- Under constant saving, a batch goes up every second, to each of its
  copies: up to 172,800 uploads a day with two copies, against 35,000 with
  ADR-0066's 5 seconds. A pool near its accounts' daily limits should use
  faster saves where saves never stop.
- On volumes that wait, a sync of random writes stores its whole block
  each time again, as before ADR-0035.
- Saves still waiting when the pool closes fail.
- The cache's write-back policy no longer risks a finished save: the save
  sends what it needs.

## Alternatives

- **Waiting for the journal's 5-second timer:** up to 5 seconds a save,
  with nothing gained.
- **A batch for each save:** one upload per save to each copy. Providers
  throttle accounts that write fast.
- **Every volume waits, with no choice:** one rule, but databases and
  virtual machine disks would have nowhere to go.
- **Renames and deletes waiting too:** unpacking an archive would wait for
  every file and folder it makes.
- **A small file's data inside its batch:** one round trip instead of two.
  Worth doing if the bench shows saves wait too long.

## Tests

`stack`: `TestSaveWaitsForItsBatch` (not before its batch is uploaded;
lost then, the file comes back on import), `TestSavesShareABatch`,
`TestSaveWithNothingNew`, `TestSaveUploadsItsBlocks` (a small block's pack
goes up at once, with no journal), `TestSaveWaitsForTheFirstSnapshot`,
`TestSaveOutlivesItsJournal`, `TestSaveEndsWithTheStack`,
`TestRunJournalCutsForSaves` (at once, no sooner than the gap after, and
through accounts going offline).

`vfs`: `TestSavesWaitForTheClouds` (a sync, a flush and a close, with the
file free meanwhile; no wait with nothing new or for a read-only handle),
`TestFastSaves`, `TestSaveGivesUp`, `TestCommitIsNoSave`,
`TestSharedHandleSaves`, `TestFolderSave`, `TestUploadWaitsForItsName`
(pieces don't wait; putting the file in place saves its blocks);
`metatest` checks
`SetFastSaves` for every namespace driver.

`server`: `TestSavedFilesOutliveTheMachine` (with the journal's timer and
the packs' set to an hour, files copied one by one come back from a copy
of the accounts taken the moment the last close returned, the last of them
sent as an upload), `TestSmallFilesOverASlowProvider` (packing with faster
saves; what waiting costs),
`TestVolumeFastSaves`, `TestJournalOffShows`; `httpapi`:
`TestVolumeFastSavesRoutes`. The web app: `SavesLine`, `FastSavesLine`
and the *How it saves* dialog.

The bench: `TestRecoveryLostMidCopy` expects back every file whose copy
finished before the machine was lost.
