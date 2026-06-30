# 2026-11-28 — Hard links

Straight after symbolic links and extended attributes, the maintainer asked
for hard links too. The plan was agreed before building: names in a table of
their own rather than a side table of extra names, name-based changes, shares
reaching a file through any of its names inside them, and restores keeping
names together. ADR-0025 records the result.

## What was decided

- **A names table** keyed by (directory, name), so a file can have any
  number of names, all alike. An inode goes with its last name and keeps a
  count of them; quota counts it once.
- **Changes name names.** `Unlink` for one name, `Delete` for all of an
  inode's; renames say which name moves; restores take names, the zero name
  being the root.
- **Names keep generations** (`names_history`), so snapshots see the names
  they saw, and every change to an inode's names re-counts them after
  keeping the record (AGENTS rule 15).
- **Migration 5** turns live and history records' names into names with
  their generations, and keeps the inode id sequence.
- **SMB, NFS and SFTP make hard links**; WebDAV and the web application see
  each name as a file. NFS's LINK was rewritten: the fork's upstream handler
  parsed SYMLINK's arguments.

## What went wrong, and what it taught

- **Lookups got slower, then faster.** Measured against the last commit,
  the first version made `Stat` 86% slower, and 188% while another caller
  wrote. Taking it apart showed the store's lookups were barely slower on
  their own; the cost was SQLite running the names-inodes join four times
  slower when lookups alternated between directories, as path lookups do.
  A scalar subquery has no such cost, and skipping the root's record on
  every lookup left `Stat` 49% faster than before. Benchmarks are now run
  alternating the two versions: run back to back, the second had looked 3x
  faster at overwrites through disk caching alone.
- **A mutant that resolved a FUSE node anywhere in the volume survived.**
  The test of files moved out of a share only looked them up by name again;
  `fuse.TestMovedOutWhileOpen` reads through a descriptor opened before the
  move, which must fail.
- **Run scripts, not the product.** In the real run, a WebDAV write read
  back over SMB at once still showed the old size: the mount lets the
  kernel keep attributes for a second (ADR-0020), as before. Python heredocs
  mangled `\1` and `\n` in a shell script twice; scripted edits now go
  through files.

## Checked

- New conformance cases (with a link-count invariant checked wherever block
  references are), upgrade tests from schema 4 with snapshot history and
  from an empty namespace, and tests in `vfs`, `fuse`, `smb`, `nfs`, `sftp`,
  `webdav`, `httpapi` and the web application; the concurrent ones
  repeated with `-race -count=10 -cpu=1,2,8`.
- 29 deliberate bugs on a copy of a read-only mount: 28 caught, 1 that
  behaves the same either way.
- `make check`, the `shares` service and the web app.
- Real runs of the SMB image: hard links over SFTP and SMB, one file
  whichever name, a name deleted and the folder restored from a snapshot,
  the pool imported on a fresh node; and data written by the last commit's
  image upgraded in place, its earlier snapshot reading as before.

## Not done

- Telling the kernel when another protocol changes a file, so SMB sees it
  at once rather than within a second.
- Owners and ACLs, locks across protocols.
