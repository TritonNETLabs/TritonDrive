# ADR-0025: Hard links

**Status:** Accepted — 2026-11-28. Amends ADR-0024, which left hard links
out; ADR-0021, whose history now keeps names too; and ADR-0020, whose
shares refused hard links.

## Context

A file had exactly one name: its record held its parent and name. Hard
links -- one file under several names -- were refused by every protocol.
`rsync -H`, `cp -a` and `tar` of trees that use them, package caches, backup
tools that deduplicate with links, and Windows' `CreateHardLink` all failed
or made copies.

## Decision

### Names live apart from inodes

The namespace has a names table: a directory, a name, the inode it names
(schema 5). The inode's record keeps the file itself -- kind, mode, size,
times, content, link target, attributes -- and a count of its names
(`links`). A directory has one name, a volume's root none, a file or link
any number.

- **An inode goes with its last name.** Deleting a name, or a directory with
  everything below it, removes names; an inode left with none is removed
  with its blocks and usage. One named elsewhere too stays.
- **Quota counts a file once**, whatever its names.
- **Changes say which name.** `meta.Change.Unlink` takes names;
  `RenameUpdate` names the name that moves; `Delete` still takes inodes, and
  removes every name. Renaming a name onto another name of the same file
  does nothing, as POSIX says.
- **Snapshots keep names.** A name a snapshot can see moves to
  `names_history` when it goes, with the generations it lived in, as inode
  records move to `history` (ADR-0021); a rename is a name going and another
  coming. Every change to an inode's names re-counts them (`links`) and
  first keeps the record a snapshot can see, so a snapshot shows each file
  with the link count it had.
- **Restores keep links together.** Names of one inode among the entries a
  restore copies become names of one copy; a name outside them is not
  brought back. Restore sources are names in the snapshot (the zero name is
  the volume's root).
- **Directories never get a second name** (`meta.ErrLinkDir`, EPERM).

### The upgrade

Migration 5 turns every record's name into a name with the record's
generations -- live records and the history's, so snapshots taken before the
upgrade see the names they saw -- and rebuilds the inode and history tables
without names, with link counts. The inode table keeps its AUTOINCREMENT
sequence, so no deleted inode's id comes back (NFS clients keep ids in
handles).

### Shares reach a file through its names inside them

NFS file handles and FUSE nodes name inodes. A handle or node is valid while
any of the inode's names is inside the share's folder
(`vfs.Volume.PathIn`), not only its first; one with no name left there is
stale. A file named in two shares is reached through each share's own
name.

| Protocol | Hard links |
| --- | --- |
| SMB | Windows makes them (`CreateHardLink`, `fsutil hardlink create`); Samba passes them to the mount, which keeps the kernel's one-node-per-file view. Link counts show. |
| NFS | LINK (rewritten in the fork: upstream read SYMLINK's arguments); GETATTR's link count; FSINFO says hard links are kept. Not across shares (NFS3ERR_XDEV). |
| SFTP | OpenSSH's `hardlink@openssh.com` (`ln` in its `sftp`), in one share. |
| WebDAV | Each name is a file. |
| Web application | Each name is a file; listings say how many names a file has, and deleting one says the file stays under the others. |

### Lookups

Lookups now read the names table, so they were measured against the last
commit (`vfs` benchmarks, the two alternated five times). The first version
made path lookups slower: `Stat` +86%, and +188% while another caller wrote.
Two findings fixed it:

- SQLite ran the join of names and inodes four times slower when lookups
  alternated between directories -- as every path lookup does -- than when
  repeated; a scalar subquery (`SELECT ... FROM inodes WHERE id = (SELECT
  inode FROM names WHERE parent = ? AND name = ?)`) does not.
- A path lookup read the root's record first, which it needs only for "/".

| Benchmark | Last commit | Now |
| --- | --- | --- |
| `Stat`, parallel | 11.3 µs | 5.7 µs (−49%) |
| `Stat` while writing | 13.3 µs | 6.7 µs (−50%) |
| Listing, parallel | 33.4 µs | 29.8 µs (−11%) |
| Small file writes, parallel | 2.78 ms | 2.73 ms |
| Overwrites (no snapshots / snapshot every 50) | 1.86 / 2.09 ms | 1.79 / 1.92 ms |

The names table is keyed by (directory, name) (`WITHOUT ROWID`), and
`links` is stored, so a lookup counts nothing.

## Consequences

- `meta.Store` gains `Link`, `Names` and `NamesAt`; `vfs.Volume` gains
  `Link`, `PathsOf` and `PathIn`, and `Entry.Links`. `PathOf` returns a
  file's first name's path.
- A share sees a file another share also names; changing it through one
  changes it for both, as hard links do on any disk. Only someone who can
  reach both folders through one share, or the administrator, can make
  that.
- The web application makes no hard links.
- Tests: the namespace conformance suite (links, names removed one at a
  time and by directory, renames of one name, snapshots, restores keeping
  links together, concurrent linking while writing and snapshotting, and a
  link-count invariant checked after every case that checks block
  references), the upgrade from schema 4 with snapshot history and from an
  empty namespace, `vfs`, FUSE (`ln`, link counts, inode numbers, a file
  moved out of the share while open), Samba (`smbclient hardlink`), NFS
  (LINK, GETATTR, across shares), SFTP, WebDAV, the API and the web
  application. Of 29 deliberate bugs, 28 were caught by a test; the other
  behaves the same either way: SQLite kept the inode sequence through the
  table rebuild, so the statement that carries it over is a guard.
- Real runs of the SMB image: hard links made with OpenSSH's `sftp` and
  over SMB, written over WebDAV through one name and read over SMB through
  the other, a name deleted and the folder restored from a snapshot, the
  pool imported on a fresh node with its links; and data written by the
  last commit's image opened by the new one, its snapshot reading as
  before.
