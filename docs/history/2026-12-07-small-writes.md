# 2026-12-07 — Small synced writes

Databases, virtual machine disks and mail stores write a few KiB at a
time, all over a file, and sync after each write. TritonDrive answered
each of those syncs by re-encrypting a whole 4 MiB block and committing
it: about 30 a second for one file, whatever the client. Now a sync of
small writes goes to a write log on the node's disk, and the writes are
put into the file's blocks a second later, many at once. ADR-0054 records
the design.

## What was found

- **Where a synced 4 KiB write's 20 to 30 ms went:** storing the new
  4 MiB block in the cache with an fsync (~17 ms), the SQLite commit's
  fsync (~9 ms), reading back and decrypting the old block (~4 ms), and
  encrypting the new one (~3 ms). Every 4 KiB written moved 4 MiB both
  ways.
- **Reads waited behind writes.** The NFS handler held its lock of the
  file while a stable write or COMMIT stored its block, so the speed
  bench's reads ran 27 a second beside the writes, 2,114 alone.
- Found while building it:
  - A write to part of a block no longer reads the block. A block lost
    from the pool is found when the write is merged, not when it is
    made. What was logged of it is dropped and counted, as the write
    would have failed before.
  - The fetch-ahead and waiting-block tests assumed a sync commits. With
    the log they write whole blocks, or expect nothing replaced.
  - Replay at start first treated any database error as a deleted file,
    and so dropped writes; it now stops the start. Records that all fail
    to open were left in the log for every later start; they are now
    marked done.
  - **NFS 4.1 got no faster at first.** An NFS request reads the file's
    entry, then takes the shared handle. NFSv4 serves a client's requests
    at once, so a read often carried the size and time from before a
    write that had just gone through the handle. The handler took that
    for a change made elsewhere: it closed the handle -- merging the
    logged writes -- and opened it again, on nearly every read. It now
    reads the entry again under the handle's lock first
    (`nfs.TestEntryFromBeforeAWriteKeepsTheFileOpen`).
  - The crash scenario first failed, with and without the log. fio's
    writing jobs without `overwrite=1` delete a file smaller than they
    need and start an empty one, and its checking run did the same. The
    job now has `overwrite=1`, and the scenario checks the file's size
    over NFS 3 and through the web app once laid out and after the
    restart. When fio fails, the runner now shows what fio said.

## What was built

- **The write log** (`vfs/writelog`): segments of 64 MiB in the data
  directory's `writelog` folder, records with a CRC each, one fsync for
  all the syncs waiting at once. A torn last record is dropped at start.
  Segments go once everything in them is merged.
- **Patches.** A write to part of a block is kept as just the bytes
  written. Each is sealed with the file's own key, bound to the file and
  the place, before it reaches the log.
- **Every client reads them.** Logged writes are kept per file, in
  memory, over the file's latest version: NFS, SMB, S3, WebDAV, SFTP and
  the web app all see them at once.
- **Merges** put a file's logged writes into its blocks in one commit:
  after a quiet second, at most ten seconds on, at 64 MiB, and before
  anything that needs them there (a commit of the file, a snapshot, a
  close, a change of time, locking a private volume).
- **NFS** lets go of the file while a sync waits for the log, so other
  clients' reads and writes go on.
- **At start**, what was not merged is read back and merged within a
  second. The node logs how much it took back.
- **Settings and figures:** `TD_WRITE_LOG` (on by default, only with the
  cache); private volumes don't log. Ten `tritondrive_write_log_*`
  metrics, and `merge` and `patched` in the commit figures.
- **Tests:** five for the log, twelve for logged writes, a benchmark, and
  every vfs test run again with the log (`make test-writelog`, in `make
  check`). Bench: `TestRecoverySyncedSmallWritesSurviveAKill`, and
  `E2E_WRITE_LOG=off` to compare.

## Measured

- In the process, with no network: 105 synced 4 KiB writes a second
  committed, 1,608 logged (`vfs.BenchmarkSyncedSmallWrites`).
- The speed bench's fio, random 4 KiB, 70% reads, on a laptop's Docker
  Desktop, where runs of the same build differ by up to two times:

  | | Reads a second | Writes a second |
  | --- | --- | --- |
  | NFS 4.1, before (2026-11-29 baseline) | 14 | 6 |
  | NFS 4.1, log off | 31 | 14 |
  | NFS 4.1, log on | 5,290 | 2,255 |
  | NFS 3, before (2026-11-29 baseline) | 27 | 11 |
  | NFS 3, log off (3 runs) | 46 to 75 | 20 to 33 |
  | NFS 3, log on (7 runs) | 442 to 1,083 | 192 to 467 |

- Sequential 1 MiB writes went up too: NFS 4.1 from 16 to 101 MiB/s,
  NFS 3 from 23 to between 65 and 85 MiB/s. Not looked into: probably the
  random job before them no longer leaves a 4 MiB block to upload for
  each 4 KiB written.
- NFS 3 mostly falls short of the 300 writes a second aimed for. Its
  server answers a connection's requests one at a time, so each stable
  write waits for its own fsync. Serving them at once, as NFS 4.1 does,
  would let them share fsyncs; that is not built.

## Checked

- `make check` passes, every vfs test run a second time with the write
  log among it.
- `TestRecoverySyncedSmallWritesSurviveAKill` passed three times in a
  row on the recovery bench. Each time all 8 MiB the four writers synced
  was still in the log at the kill. The node took it all back at the
  start, dropped no records, and fio found every write over NFS 3 at
  once, and over NFS 4.2 once merged.
- The speed bench ran with the log on and off (`E2E_WRITE_LOG=off`), on
  NFS 3 and NFS 4.1.
