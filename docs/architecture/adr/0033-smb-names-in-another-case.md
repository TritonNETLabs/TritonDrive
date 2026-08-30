# ADR-0033: SMB names in another case, without reading the folder

**Status:** Accepted — 2026-11-29. Amends ADR-0020 (Samba over the FUSE
mount).

## Context

SMB clients ignore case: Windows opens `REPORT.TXT` when the file is
`Report.txt`, and refuses to make `report.txt` beside it. TritonDrive's
names keep case, as NFS, WebDAV, SFTP and S3 need. Samba bridges the two:
when a name a client sends is not there as typed, it looks for one that
differs only in case. Unless a VFS module answers that question, Samba
reads the whole folder and compares every name.

Every file a client creates is a name not there yet, so every create reads
the folder. The speed bench (phase 3 of `test/e2e/PLAN.md`) wrote 10,000
files of 20 KiB into one folder over the Linux SMB client: at 4,400 files
it managed 1.4 files a second, with TritonDrive at 190% CPU, and the run
would have taken hours. Through the mount each read of the folder is also a
READDIRPLUS, which looks every entry up.

Samba has modules that answer the question for filesystems that can:
`vfs_glusterfs_fuse`, built into Debian's Samba, asks a FUSE mount for an
extended attribute of the folder named `glusterfs.get_real_filename:` and
the name typed, and takes its value as the name stored. It answers
`ENOATTR` as "no such file" and `EOPNOTSUPP` as "read the folder". It also
replaces the device number in Samba's file ids with a hash of the mount's
name in `/etc/mtab` -- the same in every smbd, since every share is on the
one mount.

## Decision

- **Shares load `glusterfs_fuse`**, last in `vfs objects`, after
  `shadow_copy2`.
- **The mount answers `glusterfs.get_real_filename:<name>`** on folders:
  `vfs.Volume.RealName` finds the name, and the value ends with a NUL, as
  Gluster's does: Samba 4.17 copies it as a C string without ending it.
  Each answer is counted as the share request `real_name`.
  - No match is `ENODATA`.
  - The caller must be allowed to list the folder; the upload area stays
    hidden.
  - A name with letters beyond ASCII, and any name in a snapshot's folder,
    is `EOPNOTSUPP`: Samba reads the folder, as before.
- **The namespace finds names whatever the case of their ASCII letters**
  (`meta.Store.LookupFold`), through an index SQLite builds with its own
  `NOCASE` collation (migration 7), so the portable snapshot stays readable
  by any SQLite. The query names the index: asked to order by name, the
  planner read the folder through the primary key instead.

## Consequences

- Creating a file over SMB costs one indexed lookup, not a read of the
  folder. The bench's 10,000-file scenarios over SMB run again by default:
  in the speed run `20261129-093537-speed` the Linux SMB client wrote them at 21 files a
  second and smbclient at 37, where it had slowed to 1.4 a second by 4,400
  files.
- Samba's case rules and the namespace's agree for ASCII names. For other
  letters Samba still reads the folder: SQLite's `NOCASE` folds ASCII only,
  and folding Unicode as Samba does would need a function of our own in
  the database, which other SQLite builds could not read.
- A few non-ASCII letters upper-case to ASCII in Samba (`ſ` to `S`, the
  dotless `ı` to `I`): a name typed in ASCII does not find a stored name
  spelt with them, where reading the folder would have.
- Samba's file ids now carry the hash of the mount's name instead of its
  device number. Share modes and leases match across smbd processes, as
  they must (ADR-0028).
- **Tests.** `metatest` (`LookupIgnoringCase`) for the namespace's
  contract, `sqlitemeta.TestLookupFoldUsesItsIndex` for the query plan,
  `fuse.TestRealNames` for the attribute, and `smb.TestSMBNamesInAnotherCase`
  for Samba asking the mount, through smbclient.
