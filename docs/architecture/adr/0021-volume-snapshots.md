# ADR-0021: Volume snapshots

**Status:** Accepted — 2026-11-27. Amended by ADR-0025: names have a
history of their own, beside the inode records'; by ADR-0026: records
keep owners and ACLs, and only the server restores; and by ADR-0029: the
hidden snapshots folder shows over NFS, WebDAV and SFTP too.

## Context

Mirroring and parity keep a volume when a provider is lost, but not when
its files are: a deletion, an overwrite, or ransomware encrypting a share a
Windows PC has mapped replaces the data on every copy at once. A NAS
answers that with snapshots: read-only states of a volume people can go
back to.

What shapes the design:

- **Blocks are immutable and reference-counted (ADR-0009)**, and every
  write is copy-on-write, so a snapshot never needs to copy file content:
  it only has to keep the blocks it saw referenced.
- **The namespace is one SQLite database** that is also the pool's sealed
  metadata snapshot (L3-R6) and is uploaded every fifteen minutes; it must
  not grow by the size of the volume with every snapshot.
- **Snapshots are taken hourly by default**, so taking one must cost the
  same for ten files or a million, and changes after it must stay cheap.
- **Attackers.** Ransomware arrives over a share; a stolen administrator
  sign-in arrives through the web app. Snapshots must survive the first
  without help, and can survive the second only if nothing -- an
  administrator included -- can delete them for a while.

## Decision

### Generations, and a history of records

- Each volume has a **current generation**. A snapshot records it and moves
  the volume to the next; that is the whole cost of taking one.
- Every live inode record notes the generation it was written in (`born`).
  Before a change -- content, attributes, a rename, a new entry touching
  its directory -- the store checks whether a snapshot can see the record:
  it can if the record was born at or before the newest frozen generation.
  If so, the record is first copied to a **history** table with the
  generation it died in, and its blocks gain a reference for the copy.
  Either way the live record then belongs to the current generation, so
  further changes before the next snapshot cost nothing extra.
- A deleted entry a snapshot can see moves to the history with the
  references it had; one no snapshot sees is released as before.
- **A snapshot's view of generation g** is the live records born at or
  before g, plus the history records alive at g (born ≤ g < died). Ids are
  the inodes' own, so `PathOf` and every read work on a view unchanged.
- **Deleting a snapshot** drops the history records no remaining snapshot
  falls within, and their references; blocks left with none are released
  and deleted after the usual grace (ADR-0013).
- Space grows with what changes, not with the volume: a snapshot of an idle
  volume adds one row.

Rejected: copying every record per snapshot (simple, but a million files
times forty snapshots is forty million rows, uploaded every fifteen
minutes); versioning the live table itself (every hot-path query would
filter on versions, and NFS handles name inode ids, which must stay one
row); relying on a filesystem's snapshots (the data is in cloud accounts).

### Restoring

A restore copies a snapshot's entry, with everything below it, into the
live volume as **new inodes whose files reference the same blocks**: nothing
is re-encrypted or uploaded, and it is instant. A restored file shares its
file key with the snapshot's; that is safe because every block write draws
a fresh salt (ADR-0010). New inode ids keep the rule that ids are never
reused (AGENTS rule 14). Restores count towards the quota.

- **Beside**: a copy named after the snapshot's time, extension kept
  (`report (restored 2026-11-27 10.00).docx`).
- **In place**: the live entry is deleted and the copy put back in one
  transaction, after an automatic snapshot named "Before restore", so the
  restore can be undone. Restoring `/` this way rolls the volume back.

### The schedule

Per volume: how many automatic snapshots to keep per hour, day, ISO week
and month (default 24, 14, 8, 0: about two months), the way restic's
`forget --keep-*` counts them -- the newest snapshot in each of the last N
periods that have one. A snapshot is taken in each of the finest period
kept. Manual snapshots are kept until deleted. A schedule turned off takes
no more and deletes nothing. The server runs the schedule every minute and
once at start, so a node that was down catches up.

### Security choices

- **Quota covers live data only.** Snapshot space is reported per volume.
  If it counted, ransomware rewriting a volume would hit the quota half
  way, and people would delete snapshots to keep working.
- **Snapshots are never deleted to make room.** When the pool is full,
  writes fail until someone deletes snapshots or adds space; otherwise an
  attacker could fill the disk to flush them out.
- **Locks.** A volume may lock each snapshot for N days when it is taken:
  until then nothing deletes it, the schedule and administrators included,
  and the volume cannot be deleted. Each snapshot keeps the lock it was
  taken with, so lowering the setting unlocks nothing. Locked snapshots
  cannot be deleted to free space; the lock is off by default.
- **Who.** Administrators manage, browse and restore snapshots in the web
  app; deletions, restores and schedule changes are logged. Share users
  get read-only Previous Versions over SMB, with their grants checked on
  every request.

### Over SMB: Windows' Previous Versions

The FUSE mount (ADR-0020) shows, at the top of every share, a hidden
directory `.tritondrive-snapshots` with one read-only directory per
snapshot, named `@GMT-YYYY.MM.DD-HH.MM.SS` in UTC, holding the share's
folder as that snapshot saw it; snapshots in which the folder did not yet
exist are not listed. Samba's `shadow_copy2` module (`samba-vfs-modules`,
about 2 MB) turns them into Previous Versions. Their inode numbers come
from go-fuse's automatic range, so they never meet the live files'.

## Consequences

- Taking a snapshot is one transaction; the first change to an entry after
  a snapshot adds a row copy and a reference per block of the old version.
  Measured with `vfs.BenchmarkOverwrite` (rewriting small files, three
  interleaved runs): 1.85–1.95 ms per write before snapshots existed,
  1.86–2.03 ms now without snapshots, 2.09–2.15 ms with a snapshot every
  50 writes -- the worst case, where most writes are the first change to
  their file since a snapshot. Lookups and listings are unchanged
  (`BenchmarkStatParallel`, `BenchmarkListParallel`).
- Pool imports bring snapshots with the namespace; drivers must pass the
  new `metatest` cases (views, history, deletion, locks, restores,
  snapshots taken while writing).
- Snapshots are not a backup: they live in the same pool, under the same
  keys.
- Not done: a `.snapshots` folder over NFS, WebDAV and SFTP (macOS has no
  Previous Versions; the web app covers them); per-snapshot "frees X"
  figures; removing one file from every snapshot.
