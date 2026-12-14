# ADR-0054: Logging small synced writes

**Status:** Accepted — 2026-12-07. Amends ADR-0035 (a sync of a few bytes
no longer stores their block) and Layer 3's writes (`vfs.File`). Amended
by ADR-0067: small writes are logged only on volumes with faster saves.

## Context

Blocks are 4 MiB, immutable and encrypted whole. A sync must make the
writes before it durable before it returns. So each synced random 4 KiB
write did all of this, one after another, with the file's lock held:

- read back its 4 MiB block and decrypt it;
- encrypt and hash a new one;
- write it to the cache and fsync it;
- commit the file's new version to SQLite, another fsync.

Measured in the process, no network: 20 to 30 ms a write, so 30 to 48
writes a second for one file, whatever the clients. Every 4 KiB written
moved 4 MiB both ways: 200 writes put 1 GiB in the cache.

| Where one synced 4 KiB write's ~30 ms went | Time |
| --- | --- |
| Storing the new 4 MiB block in the cache, with fsync | ~17 ms |
| The SQLite commit's fsync | ~9 ms |
| Reading back and decrypting the old block | ~4 ms |
| Encrypting and hashing the new block | ~3 ms |

The speed bench's fio, random 4 KiB, 70% reads, over NFS 3: 11 writes and
27 reads a second, half the writes waiting 1.7 s. The reads waited behind
the writes, on the NFS handler's lock of the file; alone they ran 2,114 a
second. NFS 4.1 did 6 writes a second.

## Decision

**A sync of small writes within a file appends them to a write log, and
they are merged into blocks later, many at once.**

- **Patches.** A handle keeps a write to part of a block within the
  file's committed size as a patch: the bytes written, the rest of the
  block not loaded. Patches that cover a whole block become that block.
  Writes past the end, whole blocks, and writes to a block already
  buffered go on as before.
- **The log.** A sync whose changes are patches alone, of a volume that
  is not private, does not commit. Each patch is sealed by the file's own
  data key -- AES-256-GCM under a key derived with a random salt, bound
  to the file and offset -- and appended to the log, a folder of
  segments on the node's disk (`vfs/writelog`). The sync returns once the
  log has fsynced past it; syncs waiting at the same time share one fsync.
  The log holds nothing readable without the file's key.
- **Every handle reads them.** The file's logged writes are kept in
  memory, per file, and lie over its latest committed version. A handle
  that has seen them reads that version with them over it, and follows
  each later commit of the file. A file's time is that of its last logged
  write, in every listing.
- **Merges.** A file's logged writes are merged into its blocks -- each
  block they touch read once, as the latest version has it, and stored
  with them over it -- in one commit. That happens when:
  - none has been logged for a second;
  - the oldest is ten seconds old;
  - 64 MiB of them are logged;
  - more than half of the 256 MiB all files may log is used;
  - the handle that logged them closes or flushes;
  - something needs them in the blocks: a commit of the file (theirs
    first, the commit's newer bytes over them), a snapshot of its
    volume, a change of its time, the volume made private or locked.
  The merge's blocks may wait on the cache, as a sync's do (ADR-0035).
  Then the log is told, and waits for it to be durable before the file's
  lock is let go: a later commit is never undone by its records.
- **Segments** grow to 64 MiB and are deleted oldest first, once every
  record in them is merged.
- **At start**, the records not merged are read back, opened with each
  file's key, and lie over the files again; they are merged within a
  second. A record torn by a crash was never acknowledged, and is
  dropped. A record of a file since deleted goes nowhere, as a write to
  an unlinked file does.
- **A block lost from the pool** cannot be merged: what was logged of it
  is dropped and counted, as a write needing that block fails without
  the log. The file's other blocks merge.
- **NFS** lets go of its shared handle while a stable write or a COMMIT
  waits for the log's fsync (`File.SyncLater`): other clients' reads and
  writes of the file go on meanwhile. A request reads the file's entry
  before it takes the handle, and NFSv4 serves a client's requests at
  once: an entry read before a write through the handle is read again
  under the handle's lock before it is taken for a change made
  elsewhere. Otherwise nearly every read closed the handle -- merging --
  and opened it again.
- **When the log is not used.** Without a cache, a node keeps syncing as
  before: its syncs reach the clouds before they return, and the log
  would keep acknowledged writes on local disk alone. Private volumes'
  writes are not logged: their keys may be locked at the next start.
  Past its cap, or once a write or fsync of it fails, syncs commit as
  before. `TD_WRITE_LOG=off` turns it off.

## Consequences

- A synced small write costs a small append and a shared fsync, not a
  block's re-encryption. Measured: see below.
- **Durability is as with waiting blocks (ADR-0035).** Logged writes are
  durable on the node's disk when the sync returns, and reach the clouds
  once merged and uploaded, within seconds. A node whose disk is lost
  before then loses them. They are not in the pool's metadata snapshot
  until merged.
- Errors move. A write to part of a block no longer reads the block, so
  a lost block is found when the patch is merged, not when it is
  written; what was logged of it is dropped, and counted
  (`tritondrive_write_log_lost_blocks_total`).
- Handles that have seen logged writes follow the file's latest version.
  Others keep the version they opened, as before.
- If the log's disk fails between a merge and its mark, the merged
  records may be replayed at the next start over what was written
  after them. The log stops at its first failure, and alerts can watch
  `tritondrive_write_log_broken`.
- Memory: up to 256 MiB of logged writes, by default.

### Measured

In the process, with no network (`vfs.BenchmarkSyncedSmallWrites`, four
writers on one file): 105 synced 4 KiB writes a second committed, 1,608
logged.

The speed bench's fio, random 4 KiB, 70% reads, on a laptop's Docker
Desktop. Runs of the same build differ by up to two times there, so NFS 3
shows the range of several runs:

| | Reads a second | Writes a second |
| --- | --- | --- |
| NFS 4.1, log off | 31 | 14 |
| NFS 4.1, log on | 5,290 | 2,255 |
| NFS 3, log off (3 runs) | 46 to 75 | 20 to 33 |
| NFS 3, log on (7 runs) | 442 to 1,083 | 192 to 467 |

NFS 3 mostly fell short of the 300 writes a second aimed for. Its server
answered a connection's requests one at a time, so each stable write
waited for its own fsync, with none to share it. NFS 4.1 serves them at
once, and its writes share fsyncs. Since ADR-0055, NFS 3's server does
too: 3,897 to 4,186 reads and 1,659 to 1,786 writes a second.

## Alternatives

- **Storing only the changed 256 KiB frame, as a small block named in
  the file's metadata.** No replay, and every handle sees it at once,
  but each write still costs two fsyncs and a frame's re-encryption:
  150 to 250 writes a second at best, and a change of the file format.
- **Smaller blocks for files written at random.** Sixteen times the
  cloud objects, and a format change.
- **SQLite with `synchronous=NORMAL`.** Loses acknowledged writes on a
  power cut.
- **Trims alone** -- not checking a cache hit's hash twice, one fsync
  fewer in the cache's put: 20 to 30% at most.
- **The handle alone keeping logged writes**, other opens merging first:
  simpler, but every SMB or S3 open of a busy file would force a merge.
